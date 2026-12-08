package modelpricing

import (
	"encoding/json"
	"testing"

	"pi-gateway/internal/pricing"
	"pi-gateway/internal/store"
)

func TestCurrentUsageRevaluesKnownHistoricalBillsAcrossViews(t *testing.T) {
	_, st := testService(t)
	input, cached, write, output, old := int64(330000), int64(200000), int64(0), int64(32000), int64(600000)
	r := &store.UsageRecord{AccountID: 1, APIKeyID: 2, Model: "gpt-6.1-sol", StartedAt: 1796011200000,
		InputTokens: &input, CachedTokens: &cached, CacheWriteTokens: &write, OutputTokens: &output, CostMicros: &old}
	id, err := st.StartUsageRecord(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	r.Outcome, r.UpstreamSendState, r.CompletedAt = "succeeded", "sent", r.StartedAt+1000
	if err := st.FinishUsageRecord(t.Context(), id, r); err != nil {
		t.Fatal(err)
	}

	cost, err := st.AccountUsageCost(t.Context(), 1, store.UsageRange{}, 0)
	if err != nil || cost.CostMicros != 1040000 || cost.BaseCostMicros != 600000 || cost.RepricedRequests != 1 {
		t.Fatalf("long-context current usage = %+v, %v", cost, err)
	}
	summary, err := st.UsageSummaryFor(t.Context(), store.UsageFilter{})
	if err != nil || summary.CostMicros != 1040000 {
		t.Fatalf("summary = %+v, %v", summary, err)
	}
	trend, err := st.UsageTrend(t.Context(), store.UsageFilter{}, "day")
	if err != nil || len(trend) != 1 || trend[0].CostMicros != 1040000 {
		t.Fatalf("trend = %+v, %v", trend, err)
	}
	for _, query := range []func() ([]store.UsageDimension, error){
		func() ([]store.UsageDimension, error) { return st.UsageByModel(t.Context(), store.UsageFilter{}) },
		func() ([]store.UsageDimension, error) { return st.UsageByAccount(t.Context(), store.UsageFilter{}) },
		func() ([]store.UsageDimension, error) { return st.UsageByKey(t.Context(), store.UsageFilter{}) },
	} {
		rows, err := query()
		if err != nil || len(rows) != 1 || rows[0].CostMicros != 1040000 {
			t.Fatalf("dimension = %+v, %v", rows, err)
		}
	}
	view, _, err := st.ListPricedUsageRecords(t.Context(), store.UsageFilter{})
	if err != nil || len(view) != 1 || view[0].CostMicros == nil || *view[0].CostMicros != 1040000 {
		t.Fatalf("view = %+v, %v", view, err)
	}
	var details pricing.Breakdown
	if err := json.Unmarshal([]byte(view[0].BillingDetails), &details); err != nil || !details.LongContext || details.TotalCostMicros == nil || *details.TotalCostMicros != 1040000 {
		t.Fatalf("display explanation = %+v, %v", details, err)
	}
	raw, _, err := st.ListUsageRecords(t.Context(), store.UsageFilter{})
	if err != nil || raw[0].CostMicros == nil || *raw[0].CostMicros != 600000 {
		t.Fatalf("original bill changed = %+v, %v", raw, err)
	}
}

func TestCurrentUsagePinsPricesAndQuotaIgnoresManualBillingOverride(t *testing.T) {
	s, st := testService(t)
	pinned, err := s.UsagePricing(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	input, cached, write, output := int64(1000000), int64(0), int64(0), int64(0)
	r := store.UsageRecord{Model: "gpt-6.1-sol", Outcome: "succeeded", StartedAt: 1796011200000,
		InputTokens: &input, CachedTokens: &cached, CacheWriteTokens: &write, OutputTokens: &output}
	before := pinned(r)
	p := testPrice("gpt-6.1-sol", "0.1")
	if _, err := s.SaveManual(t.Context(), s.Revision(), p, "test"); err != nil {
		t.Fatal(err)
	}
	current, err := s.UsagePricing(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if *before.CostMicros != 4000000 || *pinned(r).CostMicros != 4000000 || *current(r).CostMicros != 100000 {
		t.Fatalf("prices were not pinned or updated: %v %v %v", before, pinned(r), current(r))
	}
	quota := s.APISnapshot().Explain("gpt-6.1-sol", "standard", nil, input, cached, write, output)
	if quota.TotalCostMicros == nil || *quota.TotalCostMicros != 4000000 {
		t.Fatalf("manual quota price leaked: %+v", quota)
	}
	settings, err := st.LoadSettings(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	settings.PricingOverridesJSON = `{"gpt-6.1-sol":0.5}`
	if err := st.SaveSettings(t.Context(), settings); err != nil {
		t.Fatal(err)
	}
	current, err = s.UsagePricing(t.Context())
	if err != nil || *current(r).CostMicros != 50000 {
		t.Fatalf("current user multiplier: %v, %v", current(r), err)
	}
}

func TestCurrentUsageDoesNotTurnMissingReportsIntoFreeRequests(t *testing.T) {
	s, _ := testService(t)
	price, err := s.UsagePricing(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	for _, r := range []store.UsageRecord{
		{Model: "gpt-6.1-sol", Outcome: "succeeded", CostMicros: &zero},
		{Model: "unknown", Outcome: "succeeded", InputTokens: &zero, OutputTokens: &zero, CostMicros: &zero},
		{Model: "gpt-6.1-sol", Outcome: "running", InputTokens: &zero, OutputTokens: &zero},
	} {
		if v := price(r); v.CostMicros != nil {
			t.Fatalf("unknown request got a price: %+v", v)
		}
	}
	measured := price(store.UsageRecord{Model: "gpt-6.1-sol", Outcome: "succeeded", InputTokens: &zero, OutputTokens: &zero})
	if measured.CostMicros == nil || *measured.CostMicros != 0 {
		t.Fatalf("measured zero lost: %+v", measured)
	}
}
