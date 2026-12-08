package pricing

import (
	"testing"
	"time"
)

func TestBilledTierPreservesAPIConfirmationAndChatGPTFallback(t *testing.T) {
	for _, tc := range []struct{ sent, served, host, tier, source string }{
		{"priority", "default", "api.openai.com", "standard", "upstream"},
		{"ultrafast", "priority", "api.openai.com", "fast", "upstream"},
		{"priority", "auto", "api.openai.com", "fast", "request"},
		{"priority", "", "api.openai.com", "fast", "request"},
		{"priority", "default", "chatgpt.com", "fast", "request"},
		{"ultrafast", "auto", "chatgpt.com", "ultrafast", "request"},
		{"priority", "default", "chatgpt.com.example", "standard", "upstream"},
		{"priority", "default", "", "standard", "upstream"},
		{"", "default", "chatgpt.com", "standard", "default"},
		{"auto", "flex", "api.openai.com", "flex", "upstream"},
	} {
		tier, source := BilledTier(tc.sent, tc.served, tc.host)
		if tier != tc.tier || source != tc.source {
			t.Errorf("%+v: got %s/%s", tc, tier, source)
		}
	}
	if tier, _ := BilledTierFromDetails("priority", "default", `{"upstream_host":"chatgpt.com","sent_tier":"ultrafast","served_tier":"default"}`); tier != "ultrafast" {
		t.Fatalf("wire metadata was ignored: %s", tier)
	}
	if tier, _ := BilledTierFromDetails("priority", "", `{"sent_tier":"","served_tier":""}`); tier != "standard" {
		t.Fatalf("an explicitly omitted wire tier fell back to the client: %s", tier)
	}
	if tier, _ := BilledTierFromDetails("priority", "default", `{}`); tier != "standard" {
		t.Fatalf("legacy API default was erased: %s", tier)
	}
}

func TestDatedUltrafastUsesRequestDay(t *testing.T) {
	snapshot := BuiltinSnapshot()
	before, after := ultrafastPromotionEnd.Add(-time.Millisecond), ultrafastPromotionEnd
	for _, tc := range []struct {
		model         string
		before, after int64
	}{
		{"gpt-6.2-sol", 330000, 660000},
		{"gpt-6.2-astra", 1320000, 2640000},
		{"gpt-6.1-sol", 660000, 660000},
		{"gpt-6-astra", 3600000, 3600000},
	} {
		for _, sample := range []struct {
			at   time.Time
			want int64
		}{{before, tc.before}, {after, tc.after}, {before, tc.before}} {
			d := snapshot.ExplainAt(tc.model, "ultrafast", nil, 140000, 100000, 0, 2000, sample.at)
			if d.TotalCostMicros == nil || *d.TotalCostMicros != sample.want || d.PricedAt != sample.at.UnixMilli() {
				t.Fatalf("%s at %s: %+v, want %d", tc.model, sample.at, d, sample.want)
			}
		}
	}
	long := snapshot.ExplainAt("gpt-6.2-sol", "ultrafast", nil, 300000, 0, 0, 1000, before)
	base := snapshot.ExplainBaseAt("gpt-6.2-sol", "ultrafast", nil, 300000, 0, 0, 1000, before)
	if long.TotalCostMicros == nil || *long.TotalCostMicros != 3645000 || base.TotalCostMicros == nil || *base.TotalCostMicros != 1830000 || base.LongContext {
		t.Fatalf("promotion/context interaction: long=%+v base=%+v", long, base)
	}
}

func TestSol61APICostExplainsSixHundredVersusOneThousandForty(t *testing.T) {
	// 1,000 requests, each with 330K total input, 200K cached and 32K
	// output: $600 without context bands, $1,040 at the documented API rates.
	at := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	s := BuiltinSnapshot()
	api := s.ExplainAt("gpt-6.1-sol", "standard", nil, 330000, 200000, 0, 32000, at)
	base := s.ExplainBaseAt("gpt-6.1-sol", "standard", nil, 330000, 200000, 0, 32000, at)
	if api.TotalCostMicros == nil || *api.TotalCostMicros*1000 != 1040000000 || base.TotalCostMicros == nil || *base.TotalCostMicros*1000 != 600000000 {
		t.Fatalf("API-equivalent totals: api=%+v base=%+v", api, base)
	}
	cost, baseCost, ok := s.SubscriptionCost("gpt-6.1-sol", "priority", at, 330000, 200000, 0, 32000)
	if !ok || cost != 2600000 || baseCost != 1500000 {
		t.Fatalf("included usage fast weight = (%d,%d,%v)", cost, baseCost, ok)
	}
	for _, at := range []time.Time{ultrafastPromotionEnd.Add(-time.Second), ultrafastPromotionEnd} {
		cost, baseCost, ok := s.SubscriptionCost("gpt-6.2-sol", "ultrafast", at, 330000, 200000, 0, 32000)
		if !ok || cost != 6240000 || baseCost != 3600000 {
			t.Fatalf("included usage must not receive the API promotion: (%d,%d,%v)", cost, baseCost, ok)
		}
	}
}

func TestKnownDatedModelsAndExplicitPrices(t *testing.T) {
	s := BuiltinSnapshot()
	for _, model := range []string{"openai/GPT-6.1-SOL-2026-10-12", "gpt-6.2-sol@20261117", "gpt-6.2-astra-261117"} {
		if _, _, ok := s.Lookup(model, "standard", nil); !ok {
			t.Errorf("known dated model missing: %s", model)
		}
	}
	for _, model := range []string{"gpt-6.1-sol-2026-02-30", "gpt-6.1-sol-2099-01-01", "gpt-6.1-sol-made-up", "unknown-2026-10-12"} {
		if _, _, ok := s.Lookup(model, "standard", nil); ok {
			t.Errorf("invented a model price: %s", model)
		}
	}
	manual, _ := s.ResolveModel("gpt-6.2-sol")
	manual.Source = "manual"
	manual.Ultrafast.Input = "99"
	custom := mustSnapshot(t, manual)
	d := custom.ExplainAt("gpt-6.2-sol", "ultrafast", nil, 1000, 0, 0, 0, ultrafastPromotionEnd.Add(-time.Second))
	if d.TotalCostMicros == nil || *d.TotalCostMicros != 99000 {
		t.Fatalf("API promotion overwrote an operator price: %+v", d)
	}
}

func TestModelsDevUltrafastDerivesOnlyAnUnpricedOfficialMode(t *testing.T) {
	model, _ := BuiltinSnapshot().ResolveModel("gpt-6.2-sol")
	model.Source, model.SourceID, model.SourceURL = "external", "models-dev", "https://models.dev/api.json"
	model.Ultrafast, model.LongUltrafast = nil, nil
	snapshot := mustSnapshot(t, model)
	for _, sample := range []struct {
		at   time.Time
		want int64
	}{{ultrafastPromotionEnd.Add(-time.Millisecond), 3645000}, {ultrafastPromotionEnd, 7290000}} {
		d := snapshot.ExplainAt(model.Model, "ultrafast", nil, 300000, 0, 0, 1000, sample.at)
		if d.TotalCostMicros == nil || *d.TotalCostMicros != sample.want {
			t.Fatalf("models.dev omitted mode cost: %+v, want %d", d, sample.want)
		}
	}
	model.Ultrafast = &DecimalRates{Input: "7"}
	d := mustSnapshot(t, model).ExplainAt(model.Model, "ultrafast", nil, 1000, 0, 0, 0, ultrafastPromotionEnd.Add(-time.Second))
	if d.TotalCostMicros == nil || *d.TotalCostMicros != 7000 {
		t.Fatalf("explicit external mode overwritten: %+v", d)
	}
	model.Ultrafast, model.SourceID, model.SourceURL = nil, "operator-feed", "https://prices.example/models.json"
	d = mustSnapshot(t, model).ExplainAt(model.Model, "ultrafast", nil, 1000, 0, 0, 0, ultrafastPromotionEnd.Add(-time.Second))
	if d.TotalCostMicros != nil {
		t.Fatalf("arbitrary feed inherited unadvertised mode: %+v", d)
	}
}
