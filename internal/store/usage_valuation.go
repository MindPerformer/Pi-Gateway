package store

import (
	"context"
	"strconv"
)

// UsageValuation is a query-time estimate. The original ledger and API-key
// settlements remain immutable when the price catalog changes.
type UsageValuation struct {
	CostMicros, BaseCostMicros               *int64
	BillingDetails, PriceVersion, CostSource string
	Explain                                  func() string
}

type UsagePriceFunc func(UsageRecord) UsageValuation
type usagePricingProvider struct {
	pin func(context.Context) (UsagePriceFunc, error)
}

// SetUsagePricing installs a factory which pins one catalog/settings snapshot
// for an entire query, rather than looking up a changing price for each row.
func (s *Store) SetUsagePricing(pin func(context.Context) (UsagePriceFunc, error)) {
	var provider *usagePricingProvider
	if pin != nil {
		provider = &usagePricingProvider{pin: pin}
	}
	s.usagePricing.Store(provider)
	s.usageRevision.Add(1)
	s.invalidateAccountUsageRevisions()
}

// UsageRevision invalidates local display caches when retained consumption or
// pricing settings change. Cross-process writes still require bounded cache TTLs.
func (s *Store) UsageRevision() uint64 { return s.usageRevision.Load() }

func (s *Store) currentUsagePricing(ctx context.Context) (UsagePriceFunc, error) {
	if p := s.usagePricing.Load(); p != nil {
		return p.pin(ctx)
	}
	return nil, nil
}

// ListPricedUsageRecords is the display view; ListUsageRecords continues to
// return the recorded bill for auditing and settlement workflows.
func (s *Store) ListPricedUsageRecords(ctx context.Context, f UsageFilter) ([]UsageRecord, int64, error) {
	price, err := s.currentUsagePricing(ctx)
	if err != nil {
		return nil, 0, err
	}
	records, total, err := s.ListUsageRecords(ctx, f)
	if err != nil || price == nil {
		return records, total, err
	}
	for i := range records {
		v := price(records[i])
		if v.Explain != nil {
			v.BillingDetails = v.Explain()
		}
		records[i].CostMicros, records[i].BillingDetails = v.CostMicros, v.BillingDetails
		records[i].PriceVersion, records[i].CostSource = v.PriceVersion, v.CostSource
	}
	return records, total, nil
}

// Read only fields needed for valuation; avoid loading response/error strings
// and timing data for every row in a statistics query.
const valuationColumns = `id,api_key_id,account_id,model,requested_service_tier,service_tier,billing_details,
 outcome,status_code,upstream_send_state,input_tokens,cached_tokens,cache_write_tokens,output_tokens,
 cost_micros,started_at,completed_at`

func (s *Store) walkUsageValuations(ctx context.Context, where string, args []any, visit func(UsageRecord)) error {
	rows, err := s.QueryContext(ctx, `SELECT `+valuationColumns+` FROM usage_records WHERE `+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r UsageRecord
		if err := rows.Scan(&r.ID, &r.APIKeyID, &r.AccountID, &r.Model, &r.RequestedServiceTier, &r.ServiceTier, &r.BillingDetails,
			&r.Outcome, &r.StatusCode, &r.UpstreamSendState, &r.InputTokens, &r.CachedTokens, &r.CacheWriteTokens, &r.OutputTokens,
			&r.CostMicros, &r.StartedAt, &r.CompletedAt); err != nil {
			return err
		}
		visit(r)
	}
	return rows.Err()
}

const settledConsumption = ` AND outcome<>'running' AND (outcome='succeeded' OR upstream_send_state='sent' OR cost_micros IS NOT NULL OR input_tokens IS NOT NULL OR output_tokens IS NOT NULL)`

func (s *Store) accountCurrentUsageCost(ctx context.Context, accountID int64, interval UsageRange, settledBefore int64, price UsagePriceFunc) (*UsageCost, error) {
	where, args := usageWhere(UsageFilter{UsageRange: interval, AccountID: accountID})
	where += settledConsumption
	if settledBefore > 0 {
		where += ` AND completed_at<=?`
		args = append(args, settledBefore)
	}
	var result UsageCost
	err := s.walkUsageValuations(ctx, where, args, func(r UsageRecord) {
		result.addValuation(r, price(r))
	})
	return &result, err
}

func (result *UsageCost) addValuation(r UsageRecord, v UsageValuation) {
	if v.CostMicros == nil {
		result.UnpricedRequests++
		return
	}
	result.PricedRequests++
	result.CostMicros += *v.CostMicros
	if v.BaseCostMicros != nil {
		result.BaseCostMicros += *v.BaseCostMicros
	}
	if r.CostMicros == nil || *r.CostMicros != *v.CostMicros {
		result.RepricedRequests++
		result.RepricedMicros += *v.CostMicros
	}
}

// currentUsageTotals leaves SQL's token/latency statistics untouched and
// replaces only monetary aggregates with current prices, including old bills
// which already had a (possibly obsolete) non-NULL amount.
func (s *Store) currentUsageTotals(ctx context.Context, f UsageFilter, key func(UsageRecord) string) (map[string]int64, error) {
	price, err := s.currentUsagePricing(ctx)
	if err != nil || price == nil {
		return nil, err
	}
	where, args := usageWhere(f)
	totals := map[string]int64{}
	err = s.walkUsageValuations(ctx, where, args, func(r UsageRecord) {
		if v := price(r); v.CostMicros != nil {
			totals[key(r)] += *v.CostMicros
		}
	})
	return totals, err
}

func usageDimensionKey(kind string, r UsageRecord) string {
	switch kind {
	case "model":
		return r.Model
	case "key":
		return strconv.FormatInt(r.APIKeyID, 10)
	default:
		return strconv.FormatInt(r.AccountID, 10)
	}
}
