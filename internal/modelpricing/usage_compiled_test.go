package modelpricing

import (
	"math"
	"sync"
	"testing"
	"time"

	"pi-gateway/internal/pricing"
	"pi-gateway/internal/store"
)

func TestCompiledUsageAmountsMatchReferenceAcrossTiersAndTime(t *testing.T) {
	s, st := testService(t)
	partial := pricing.ModelPrice{Model: "compiled-partial", Standard: &pricing.DecimalRates{
		Input: "0.000000000000000001", Output: "0.333333333333333333",
	}, ContextMode: "unpriced", ContextThreshold: 272000}
	if _, err := s.SaveManual(t.Context(), s.Revision(), partial, "test"); err != nil {
		t.Fatal(err)
	}
	settings, err := st.LoadSettings(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	settings.PricingOverridesJSON = "{\"gpt-6.1-sol\":0.12345678901234568}"
	if err := st.SaveSettings(t.Context(), settings); err != nil {
		t.Fatal(err)
	}
	price, err := s.UsagePricing(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	overrides := map[string]float64{"gpt-6.1-sol": 0.12345678901234568}
	for _, record := range compiledUsageRecords() {
		assertCompiledUsageReference(t, s.Snapshot(), overrides, record, price(record))
	}
}

func compiledUsageRecords() []store.UsageRecord {
	var records []store.UsageRecord
	for _, model := range []string{"gpt-6.1-sol", "gpt-6.2-sol", "gpt-5.5-pro", "compiled-partial", "unknown"} {
		for _, tier := range []string{"standard", "priority", "flex", "ultrafast", "unknown"} {
			records = appendCompiledUsageCases(records, model, tier)
		}
	}
	missing := compiledUsageRecord("gpt-6.1-sol", "standard", 0, 0, 0, 0)
	missing.InputTokens = nil
	running := compiledUsageRecord("gpt-6.1-sol", "standard", 0, 0, 0, 0)
	running.Outcome = "running"
	legacy := compiledUsageRecord("gpt-6.1-sol", "priority", 18103, 0, 0, 910)
	legacy.CachedTokens, legacy.CacheWriteTokens = nil, nil
	return append(records, missing, running, legacy)
}

func appendCompiledUsageCases(records []store.UsageRecord, model, tier string) []store.UsageRecord {
	for _, tokens := range [][4]int64{{}, {1, 0, 0, 1}, {271999, 17001, 27, 911}, {272000, 0, 0, 7}, {272001, 0, 0, 7}, {math.MaxInt64, 0, 0, 0}, {1, math.MaxInt64, math.MaxInt64, 1}, {-1, 0, 0, 0}} {
		r := compiledUsageRecord(model, tier, tokens[0], tokens[1], tokens[2], tokens[3])
		r.StartedAt = time.Date(2027, 3, 1, 7, 59, 59, 0, time.UTC).UnixMilli()
		records = append(records, r)
		r.StartedAt += 1000
		records = append(records, r)
	}
	return records
}

func compiledUsageRecord(model, tier string, input, cached, write, output int64) store.UsageRecord {
	return store.UsageRecord{Model: model, RequestedServiceTier: tier, Outcome: "succeeded",
		InputTokens: &input, CachedTokens: &cached, CacheWriteTokens: &write, OutputTokens: &output}
}

func assertCompiledUsageReference(t *testing.T, snapshot *pricing.Snapshot, overrides map[string]float64, r store.UsageRecord, got store.UsageValuation) {
	t.Helper()
	tier, _ := pricing.BilledTierFromDetails(r.RequestedServiceTier, r.ServiceTier, r.BillingDetails)
	rule, source, known := snapshot.LookupAt(r.Model, tier, overrides, time.UnixMilli(r.StartedAt))
	var want, wantBase *int64
	if known && r.Outcome != "running" && r.InputTokens != nil && r.OutputTokens != nil {
		want = compiledReferenceCost(rule, r)
		rule.LongContextThreshold, rule.LongContext, rule.UnpricedLongContext = 0, nil, false
		wantBase = compiledReferenceCost(rule, r)
	}
	if !sameCompiledAmount(got.CostMicros, want) || !sameCompiledAmount(got.BaseCostMicros, wantBase) {
		t.Fatalf("model=%s tier=%s at=%d compiled amount/base=%v/%v reference=%v/%v", r.Model, tier, r.StartedAt,
			got.CostMicros, got.BaseCostMicros, want, wantBase)
	}
	if got.PriceVersion != snapshot.Version() || got.CostSource != "current:"+source {
		t.Fatalf("valuation metadata changed: %+v", got)
	}
}

func compiledReferenceCost(rule pricing.Rule, r store.UsageRecord) *int64 {
	cost, ok := pricing.Cost(rule, count(r.InputTokens), count(r.CachedTokens), count(r.CacheWriteTokens), count(r.OutputTokens))
	if !ok {
		return nil
	}
	return &cost
}

func sameCompiledAmount(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func TestCompiledUsageCalculatorConcurrentQuery(t *testing.T) {
	s, _ := testService(t)
	price, err := s.UsagePricing(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	r := compiledUsageRecord("gpt-6.1-sol", "priority", 330000, 200000, 0, 32000)
	r.StartedAt = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC).UnixMilli()
	snapshot := s.Snapshot()
	rule, _, _ := snapshot.LookupAt(r.Model, "fast", nil, time.UnixMilli(r.StartedAt))
	want := compiledReferenceCost(rule, r)
	rule.LongContextThreshold, rule.LongContext, rule.UnpricedLongContext = 0, nil, false
	wantBase := compiledReferenceCost(rule, r)
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 20 {
				got := price(r)
				if !sameCompiledAmount(got.CostMicros, want) || !sameCompiledAmount(got.BaseCostMicros, wantBase) {
					t.Errorf("concurrent cached valuation differs from reference")
					return
				}
			}
		})
	}
	workers.Wait()
}

func TestCompiledUsageAliasSeparatesDatedPrices(t *testing.T) {
	s, _ := testService(t)
	model, _ := pricing.BuiltinSnapshot().ResolveModel("gpt-6.2-sol")
	model.Aliases = []string{"custom-promo-alias"}
	snapshot, err := pricing.NewSnapshot("alias-test", []pricing.ModelPrice{model})
	if err != nil {
		t.Fatal(err)
	}
	s.snapshot.Store(snapshot)
	price, err := s.UsagePricing(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	r := compiledUsageRecord("custom-promo-alias", "ultrafast", 10000, 0, 0, 0)
	boundary := time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC).UnixMilli()
	for _, at := range []int64{boundary - 1, boundary, boundary - 1} {
		r.StartedAt = at
		assertCompiledUsageReference(t, snapshot, nil, r, price(r))
	}
}
