package store

import (
	"context"
	"errors"
	"sort"
)

// QuotaUsageCall retains only the data needed by quota-window and delta fits.
// The full billing JSON is discarded after it has been priced once.
type QuotaUsageCall struct {
	At, CompletedAt, Tokens, CostMicros, BaseCostMicros int64
	StatusCode                                          int
	Succeeded, Billable, Priced                         bool
}

type AccountUsageSnapshot struct {
	Cost       UsageCost
	FirstOwnAt int64
	calls      []QuotaUsageCall
}

// LoadAccountUsageSnapshot values the retained ledger once for both the total
// and all quota windows. It is request-scoped; callers cache only its small
// aggregate views, never an unbounded copy of the historical ledger.
func (s *Store) LoadAccountUsageSnapshot(ctx context.Context, accountID, quotaSince int64,
	quotaPrice func(UsageRecord) (int64, int64, bool)) (*AccountUsageSnapshot, error) {
	if accountID <= 0 {
		return nil, errors.New("store: account usage snapshot requires an account")
	}
	price, err := s.currentUsagePricing(ctx)
	if err != nil {
		return nil, err
	}
	out := &AccountUsageSnapshot{}
	if price == nil {
		cost, err := s.AccountUsageCost(ctx, accountID, UsageRange{}, 0)
		if err != nil {
			return nil, err
		}
		out.Cost = *cost
	}
	if quotaPrice != nil {
		revision := s.QuotaCoverageRevision()
		if err := s.QueryRowContext(ctx, `SELECT coalesce(min(started_at),0) FROM usage_records WHERE outcome<>'running'`).Scan(&out.FirstOwnAt); err != nil {
			return nil, err
		}
		s.observeUsageCoverage(out.FirstOwnAt, revision)
	}
	if price == nil && quotaPrice == nil {
		return out, nil
	}
	where, args := usageWhere(UsageFilter{AccountID: accountID})
	where += settledConsumption
	if price == nil && quotaSince > 0 {
		where += ` AND started_at>=?`
		args = append(args, quotaSince)
	}
	err = s.walkUsageValuations(ctx, where, args, func(r UsageRecord) {
		out.addRecord(r, price, quotaPrice, quotaSince)
	})
	if err != nil {
		return nil, err
	}
	// A quota window is a time slice of this account's compact ledger. Sort
	// once here so every window can seek directly to its own interval.
	sort.Slice(out.calls, func(i, j int) bool {
		if out.calls[i].At != out.calls[j].At {
			return out.calls[i].At < out.calls[j].At
		}
		return out.calls[i].CompletedAt < out.calls[j].CompletedAt
	})
	return out, nil
}

func (s *AccountUsageSnapshot) addRecord(r UsageRecord, price UsagePriceFunc,
	quotaPrice func(UsageRecord) (int64, int64, bool), quotaSince int64) {
	if price != nil {
		s.Cost.addValuation(r, price(r))
	}
	if quotaPrice != nil && r.StartedAt >= quotaSince && quotaEligible(r) {
		s.calls = append(s.calls, newQuotaUsageCall(r, quotaPrice))
	}
}

func quotaEligible(r UsageRecord) bool {
	return r.Outcome != "failed" || r.UpstreamSendState != "not_sent" && r.StatusCode < 400
}

func newQuotaUsageCall(r UsageRecord, price func(UsageRecord) (int64, int64, bool)) QuotaUsageCall {
	c := QuotaUsageCall{At: r.StartedAt, CompletedAt: r.CompletedAt, StatusCode: r.StatusCode,
		Succeeded: r.Outcome == "succeeded", Billable: true}
	var input, output int64
	if r.InputTokens != nil {
		input = *r.InputTokens
		if r.CachedTokens != nil {
			input -= *r.CachedTokens
		}
		if r.CacheWriteTokens != nil {
			input -= *r.CacheWriteTokens
		}
	}
	if r.OutputTokens != nil {
		output = *r.OutputTokens
	}
	c.Tokens = max(0, input+output)
	if r.InputTokens != nil && r.OutputTokens != nil && input <= 0 && output <= 0 {
		c.Billable = false
		return c
	}
	c.CostMicros, c.BaseCostMicros, c.Priced = price(r)
	return c
}

func (s *AccountUsageSnapshot) QuotaUsage(interval UsageRange, settledBefore int64, visit func(QuotaUsageCall)) *QuotaUsageCost {
	out := &QuotaUsageCost{FirstOwnAt: s.FirstOwnAt}
	lo := 0
	if interval.Start != 0 {
		lo = sort.Search(len(s.calls), func(i int) bool { return s.calls[i].At >= interval.Start })
	}
	hi := len(s.calls)
	if interval.End != 0 {
		hi = sort.Search(len(s.calls), func(i int) bool { return s.calls[i].At >= interval.End })
	}
	if hi < lo {
		hi = lo
	}
	for _, c := range s.calls[lo:hi] {
		if !quotaCallIncluded(c, interval, settledBefore) {
			continue
		}
		if c.Succeeded && c.At > out.LastSuccessfulAt {
			out.LastSuccessfulAt = c.At
		}
		if !c.Billable {
			continue
		}
		if visit != nil {
			visit(c)
		}
		if !c.Priced {
			out.Usage.UnpricedRequests++
			continue
		}
		out.Usage.PricedRequests++
		out.Usage.CostMicros += c.CostMicros
		out.Usage.BaseCostMicros += c.BaseCostMicros
		out.BaseCostMicros += c.BaseCostMicros
	}
	return out
}

func quotaCallIncluded(c QuotaUsageCall, interval UsageRange, settledBefore int64) bool {
	return (interval.Start == 0 || c.At >= interval.Start) && (interval.End == 0 || c.At < interval.End) &&
		(settledBefore <= 0 || c.CompletedAt <= settledBefore)
}

// AccountQuotaCalls is the uncached single-window path used by diagnostic and
// calculation callers which do not already have a request-local snapshot.
func (s *Store) AccountQuotaCalls(ctx context.Context, accountID int64, interval UsageRange, settledBefore int64,
	price func(UsageRecord) (int64, int64, bool), visit func(QuotaUsageCall)) (*QuotaUsageCost, error) {
	return s.AccountQuotaUsage(ctx, accountID, interval, settledBefore, func(r UsageRecord) (int64, int64, bool) {
		c := newQuotaUsageCall(r, price)
		if visit != nil {
			visit(c)
		}
		return c.CostMicros, c.BaseCostMicros, c.Priced
	})
}
