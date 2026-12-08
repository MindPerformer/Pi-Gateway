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
		rule   pricing.Rule
		source string
		ok     bool
	}
	var rules sync.Map
	return func(r store.UsageRecord) store.UsageValuation {
		tier, source := pricing.BilledTierFromDetails(r.RequestedServiceTier, r.ServiceTier, r.BillingDetails)
		at := time.UnixMilli(r.StartedAt)
		input, cached, write, output := count(r.InputTokens), count(r.CachedTokens), count(r.CacheWriteTokens), count(r.OutputTokens)
		key := ruleKey{r.Model, tier, pricing.APITierFactor(r.Model, tier, at)}
		value, found := rules.Load(key)
		if !found {
			rule, priceSource, ok := snapshot.LookupAt(r.Model, tier, overrides, at)
			value = cachedRule{rule, priceSource, ok}
			rules.Store(key, value)
		}
		selected := value.(cachedRule)
		v := store.UsageValuation{PriceVersion: snapshot.Version(), CostSource: "current:" + selected.source}
		// An absent usage report is not a measured zero. Token subcategories
		// absent from older records are zero, like the upstream parser.
		hasUsage := r.Outcome != "running" && r.InputTokens != nil && r.OutputTokens != nil
		if hasUsage && selected.ok {
			if cost, ok := pricing.Cost(selected.rule, input, cached, write, output); ok {
				v.CostMicros = &cost
			}
			base := selected.rule
			base.LongContextThreshold, base.LongContext, base.UnpricedLongContext = 0, nil, false
			if cost, ok := pricing.Cost(base, input, cached, write, output); ok {
				v.BaseCostMicros = &cost
			}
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

func count(v *int64) int64 {
	if v != nil {
		return *v
	}
	return 0
}
