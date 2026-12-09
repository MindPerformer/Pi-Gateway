package modelpricing

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"pi-gateway/internal/pricing"
	"pi-gateway/internal/store"
)

// UsagePricing pins the active catalog and user overrides once per display
// query. Historical requests are valued at today's catalog, with time-limited
// service-tier multipliers selected at the request's original timestamp.
func (s *Service) UsagePricing(ctx context.Context) (store.UsagePriceFunc, error) {
	snapshot := s.Snapshot()
	settings, err := s.store.LoadSettings(ctx, nil)
	if err != nil {
		return nil, err
	}
	overrides := map[string]float64{}
	_ = json.Unmarshal([]byte(settings.PricingOverridesJSON), &overrides)
	type ruleKey struct {
		model, tier string
		factor      float64
	}
	type cachedRule struct {
		calculator *pricing.CostCalculator
		source     string
		ok         bool
	}
	var rules sync.Map
	return func(r store.UsageRecord) store.UsageValuation {
		// Subscription allowance is not API spend, even if the same bare
		// model ID has a configured developer API price.
		if r.RequestKind == store.RequestKindGeminiSubscription {
			return store.UsageValuation{PriceVersion: r.PriceVersion, CostSource: "google_ai_ultra_plan", Explain: func() string { return r.BillingDetails }}
		}
		tier, source := pricing.BilledTierFromDetails(r.RequestedServiceTier, r.ServiceTier, r.BillingDetails)
		at := time.UnixMilli(r.StartedAt)
		input, cached, write, output := count(r.InputTokens), count(r.CachedTokens), count(r.CacheWriteTokens), count(r.OutputTokens)
		key := ruleKey{r.Model, tier, snapshot.PriceTimeFactor(r.Model, tier, at)}
		value, found := rules.Load(key)
		if !found {
			rule, priceSource, ok := snapshot.LookupAt(r.Model, tier, overrides, at)
			selected := cachedRule{source: priceSource, ok: ok}
			if ok {
				selected.calculator = pricing.CompileCost(rule)
			}
			value = selected
			rules.Store(key, value)
		}
		selected := value.(cachedRule)
		v := store.UsageValuation{PriceVersion: snapshot.Version(), CostSource: "current:" + selected.source}
		// An absent usage report is not a measured zero. Token subcategories
		// absent from older records are zero, like the upstream parser.
		hasUsage := r.Outcome != "running" && r.InputTokens != nil && r.OutputTokens != nil
		if hasUsage && selected.ok {
			setUsageAmounts(&v, selected.calculator, input, cached, write, output)
		}
		// Only the paginated detail view needs an explanation. Aggregations
		// avoid serializing two full price breakdowns per historical request.
		v.Explain = func() string {
			d := snapshot.ExplainAt(r.Model, tier, overrides, input, cached, write, output, at)
			d.TierSource = source
			var recorded pricing.Breakdown
			_ = json.Unmarshal([]byte(r.BillingDetails), &recorded)
			d.SentTier, d.ServedTier, d.UpstreamHost, d.PricedAt = recorded.SentTier, recorded.ServedTier, recorded.UpstreamHost, r.StartedAt
			if !hasUsage {
				d.TotalCostMicros, d.BaseCostMicros, d.ContextCostMicros = nil, nil, nil
				d.UnavailableReason = "missing_usage"
			}
			raw, _ := json.Marshal(d)
			return string(raw)
		}
		return v
	}, nil
}

func setUsageAmounts(v *store.UsageValuation, calculator *pricing.CostCalculator, input, cached, write, output int64) {
	cost, base, costOK, baseOK := calculator.CostAndBase(input, cached, write, output)
	if costOK {
		v.CostMicros = &cost
	}
	if baseOK {
		v.BaseCostMicros = &base
	}
}

func count(v *int64) int64 {
	if v != nil {
		return *v
	}
	return 0
}
