package admin

import (
	"context"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"pi-gateway/internal/pricing"
	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"
)

// A smaller, rounded quota share is too coarse to extrapolate reliably.
const quotaEstimateFloor = 5.0

func (s *Server) quotaPriceSnapshot() *pricing.Snapshot {
	if s.pricing != nil {
		if snapshot := s.pricing.APISnapshot(); snapshot != nil {
			return snapshot
		}
	}
	return pricing.BuiltinSnapshot()
}

func quotaRecordPrice(snapshot *pricing.Snapshot, record store.UsageRecord) (cost, base int64, ok bool) {
	if record.InputTokens == nil || record.OutputTokens == nil {
		return 0, 0, false
	}
	var cached, write int64
	if record.CachedTokens != nil {
		cached = *record.CachedTokens
	}
	if record.CacheWriteTokens != nil {
		write = *record.CacheWriteTokens
	}
	tier, _ := pricing.BilledTierFromDetails(record.RequestedServiceTier, record.ServiceTier, record.BillingDetails)
	return snapshot.SubscriptionCost(record.Model, tier, time.UnixMilli(record.StartedAt),
		*record.InputTokens, cached, write, *record.OutputTokens)
}

func (s *Server) buildQuotaWindowCostForReport(ctx context.Context, accountID int64, window quota.Window, report *quota.Report, asOf, now int64, expectedRefresh ...string) quotaWindowCost {
	cost := quotaWindowCost{LimitID: window.LimitID, Role: window.Role, AsOf: asOf}
	if window.ResetAt <= 0 || window.WindowSeconds <= 0 || window.WindowSeconds > window.ResetAt/1000 {
		cost.UnavailableReason = "missing_window"
		if window.WindowSeconds >= 0 && (window.ResetAt <= 0 || window.WindowSeconds <= window.ResetAt/1000) {
			s.tryQuotaSpend(ctx, accountID, window, report, asOf, now, &cost)
		}
		return cost
	}
	cost.StartAt = window.ResetAt - window.WindowSeconds*1000
	if asOf <= 0 || asOf > now || asOf < cost.StartAt || asOf >= window.ResetAt {
		cost.UnavailableReason = "missing_snapshot"
		return cost
	}
	var calls []quotaConsumedCall
	var firstUnpriced, lastUnpricedSettlement int64
	var unpricedSuccess bool
	usage, err := s.quotaUsage(ctx, accountID, store.UsageRange{Start: cost.StartAt, End: asOf}, asOf,
		func(call store.QuotaUsageCall) {
			calls = append(calls, quotaConsumedCall{at: call.At, answered: call.StatusCode < 400})
			if !call.Priced {
				if firstUnpriced == 0 || call.At < firstUnpriced {
					firstUnpriced = call.At
				}
				lastUnpricedSettlement = max(lastUnpricedSettlement, call.At, call.CompletedAt)
				unpricedSuccess = unpricedSuccess || call.Succeeded
			}
		})
	if err != nil {
		cost.UnavailableReason = "query_failed"
		return cost
	}
	cost.Usage = &usage.Usage
	cost.Unknown = usage.Usage.UnpricedRequests > 0 && usage.Usage.PricedRequests == 0
	switch {
	case window.ResetAt <= now:
		cost.UnavailableReason = "expired"
	case math.IsNaN(window.UsedPercent) || math.IsInf(window.UsedPercent, 0) || window.UsedPercent < 0 || window.UsedPercent > 100:
		cost.UnavailableReason = "no_consumption"
	case quotaHasPaidBalance(report):
		cost.UnavailableReason = "credits"
	default:
		mixed, readErr := s.quotaPaidAfterExhaustion(ctx, accountID, window, report, asOf, calls)
		if readErr != nil {
			cost.UnavailableReason = "query_failed"
			return cost
		}
		switch {
		case mixed:
			cost.UnavailableReason = "credits"
		case window.UsedPercent < quotaEstimateFloor:
			cost.UnavailableReason = "low_usage"
		case usage.FirstOwnAt == 0 || usage.FirstOwnAt > cost.StartAt:
			cost.UnavailableReason = "incomplete_history"
		case usage.Usage.PricedRequests+usage.Usage.UnpricedRequests == 0:
			cost.UnavailableReason = "no_usage"
		case usage.Usage.UnpricedRequests > 0:
			cost.UnavailableReason = "unpriced"
			if !unpricedSuccess && firstUnpriced > 0 {
				s.tryQuotaBeforeFailedUsage(ctx, accountID, window, asOf, firstUnpriced, &cost)
			}
		case usage.Usage.CostMicros <= 0:
			cost.UnavailableReason = "no_usage"
		default:
			total := float64(usage.Usage.CostMicros) / 1e6 * 100 / window.UsedPercent
			base := float64(usage.BaseCostMicros) / 1e6 * 100 / window.UsedPercent
			setQuotaEstimate(&cost, window.UsedPercent, total, base)
			cost.EstimateSource = "current"
			estimate := &store.QuotaEstimate{AccountID: accountID, LimitID: window.LimitID, Role: window.Role,
				StartAt: cost.StartAt, ResetAt: window.ResetAt, AsOf: asOf, UsedPercent: window.UsedPercent,
				TotalUSD: total, BaseTotalUSD: base}
			if len(expectedRefresh) > 0 {
				estimate.ExpectedRefreshToken = expectedRefresh[0]
			}
			s.persistQuotaEstimate(ctx, estimate)
		}
	}
	// Coverage and fit thresholds choose the best source; they do not
	// suppress a rough value from an otherwise valid current observation.
	observedFallback := cost.UnavailableReason == "low_usage" || cost.UnavailableReason == "unpriced" ||
		cost.UnavailableReason == "incomplete_history" || cost.UnavailableReason == "no_usage"
	if cost.UnavailableReason == "low_usage" || cost.UnavailableReason == "no_usage" {
		s.carryQuotaEstimate(ctx, accountID, window, &cost)
		if cost.UnavailableReason == "low_usage" || cost.UnavailableReason == "no_usage" {
			s.tryPreviousWeeklySpend(ctx, accountID, window, report, asOf, &cost)
		}
	}
	// A strictly observed tail can be calibrated without full-cycle coverage.
	// Prefer it to the generic fit and never save a fit around unpriced calls
	// as new rollover evidence.
	if (cost.UnavailableReason == "unpriced" || cost.UnavailableReason == "incomplete_history") && firstUnpriced > 0 {
		if !unpricedSuccess && lastUnpricedSettlement < asOf {
			s.tryQuotaSpendSince(ctx, accountID, window, report, asOf, now, lastUnpricedSettlement, &cost)
		}
		// Only the tail needs a reading after the last unknown settlement.
		// A successful unpriced call can consume quota, so do not use the
		// simple prefix or tail recovery for it. A masked fit instead
		// requires independent observed movement outside all dirty spans.
		if cost.UnavailableReason == "unpriced" || cost.UnavailableReason == "incomplete_history" {
			s.tryQuotaSpendAcrossGaps(ctx, accountID, window, report, asOf, &cost)
		}
	}
	if cost.UnavailableReason == "incomplete_history" || cost.UnavailableReason == "credits" {
		if firstUnpriced > 0 {
			expectedRefresh = nil
		}
		s.recoverQuotaEstimate(ctx, accountID, window, report, asOf, now, &cost, expectedRefresh...)
	}
	if observedFallback && cost.EstimatedTotalUSD == nil && cost.UnavailableReason != "credits" &&
		(report == nil || report.Error == "") {
		setObservedQuotaEstimate(&cost, window.UsedPercent)
	}
	return cost
}

// Use only the priced portion of the account's settled, window-aligned
// spend. Unknown usage stays unknown in the ledger. This rough display
// value is not independent evidence and must never be saved for rollover.
func setObservedQuotaEstimate(cost *quotaWindowCost, used float64) {
	if cost.Usage == nil || cost.Usage.CostMicros <= 0 || used <= 0 || used > 100 ||
		math.IsNaN(used) || math.IsInf(used, 0) {
		return
	}
	share := used / 100
	total := float64(cost.Usage.CostMicros) / 1e6 / share
	base := float64(cost.Usage.BaseCostMicros) / 1e6 / share
	if math.IsInf(total, 0) || math.IsInf(base, 0) || math.IsNaN(base) {
		return
	}
	setQuotaEstimate(cost, used, total, base)
	cost.EstimateSource, cost.EstimateMethod, cost.UnavailableReason = "current", "observed_ratio", ""
	cost.Partial = true
}

// Revalue a genuinely observed, fully priced prefix before the failed calls.
// Its historical estimate is independent of their unknown consumption.
func (s *Server) tryQuotaBeforeFailedUsage(ctx context.Context, accountID int64, window quota.Window, asOf, firstUnpriced int64, cost *quotaWindowCost) {
	points, err := s.quotaReadings(ctx, accountID, window.LimitID, window.Role, cost.StartAt, asOf)
	if err != nil {
		cost.UnavailableReason = "query_failed"
		return
	}
	previous, err := s.quotaEstimate(ctx, accountID, window.LimitID, window.Role)
	if err != nil {
		cost.UnavailableReason = "query_failed"
		return
	}
	if quotaEstimateMatchesCycle(previous, window, cost.StartAt, asOf) {
		var duplicate bool
		for _, point := range points {
			duplicate = duplicate || point.At == previous.AsOf
		}
		if !duplicate {
			points = append(points, store.QuotaReading{At: previous.AsOf, ResetAt: previous.ResetAt,
				WindowSeconds: window.WindowSeconds, UsedPercent: previous.UsedPercent})
			sort.Slice(points, func(i, j int) bool { return points[i].At < points[j].At })
		}
	}
	current := store.QuotaReading{At: asOf, ResetAt: window.ResetAt, WindowSeconds: window.WindowSeconds, UsedPercent: window.UsedPercent}
	points = quotaCycleReadings(points, current)
	var anchor store.QuotaReading
	last := current
	for i := len(points) - 1; i >= 0; i-- {
		point := points[i]
		if point.ResetAt != window.ResetAt || point.WindowSeconds != window.WindowSeconds ||
			point.HasBalance || math.IsNaN(point.UsedPercent) || point.UsedPercent < 0 || point.UsedPercent > last.UsedPercent {
			break
		}
		if point.At < firstUnpriced && point.UsedPercent >= quotaEstimateFloor && point.UsedPercent < 100 {
			anchor = point
			break
		}
		last = point
	}
	if anchor.At == 0 {
		return
	}
	late := false
	usage, err := s.quotaUsage(ctx, accountID, store.UsageRange{Start: cost.StartAt, End: anchor.At}, asOf,
		func(call store.QuotaUsageCall) { late = late || call.CompletedAt > anchor.At })
	if err != nil {
		cost.UnavailableReason = "query_failed"
		return
	}
	if late || usage.FirstOwnAt == 0 || usage.FirstOwnAt > cost.StartAt ||
		usage.Usage.UnpricedRequests > 0 || usage.Usage.CostMicros <= 0 {
		return
	}
	total := float64(usage.Usage.CostMicros) / 1e6 * 100 / anchor.UsedPercent
	if !quotaEstimateCoversKnownUsage(cost, window.UsedPercent, total) {
		return
	}
	setQuotaEstimate(cost, window.UsedPercent, total, float64(usage.BaseCostMicros)/1e6*100/anchor.UsedPercent)
	cost.EstimateSource, cost.EstimateMethod, cost.PreviousAt, cost.UnavailableReason = "history", "clean_prefix", anchor.At, ""
}

// A recovered rate must still explain at least the current known spend.
// Allow one percentage point for the provider's rounded quota reading.
func quotaEstimateCoversKnownUsage(cost *quotaWindowCost, used, total float64) bool {
	return cost.Usage == nil || float64(cost.Usage.CostMicros)/1e6 <= total*min(100, used+1)/100
}

func (s *Server) recoverQuotaEstimate(ctx context.Context, accountID int64, window quota.Window, report *quota.Report, asOf, now int64, cost *quotaWindowCost, expectedRefresh ...string) {
	carried, err := s.carryExhaustedQuotaEstimate(ctx, accountID, window, report, asOf, cost)
	if err != nil {
		cost.UnavailableReason = "query_failed"
		return
	}
	if !carried {
		s.tryQuotaSpend(ctx, accountID, window, report, asOf, now, cost, expectedRefresh...)
	}
}

// A later call cannot increase a full-cycle value already established before
// exhaustion. Keep that known estimate, with its origin, while displaying all
// recorded usage separately. A reset or an identity change invalidates it.
func (s *Server) carryExhaustedQuotaEstimate(ctx context.Context, accountID int64, window quota.Window, report *quota.Report, asOf int64, cost *quotaWindowCost) (bool, error) {
	if window.UsedPercent != 100 || quotaHasPaidBalance(report) {
		return false, nil
	}
	previous, err := s.quotaEstimate(ctx, accountID, window.LimitID, window.Role)
	if err != nil || !quotaEstimateMatchesCycle(previous, window, cost.StartAt, asOf) {
		return false, err
	}
	points, err := s.quotaReadings(ctx, accountID, window.LimitID, window.Role, previous.AsOf, asOf)
	if err != nil {
		return false, err
	}
	if len(points) == 0 || points[0].At > previous.AsOf {
		points = append([]store.QuotaReading{{At: previous.AsOf, ResetAt: previous.ResetAt, UsedPercent: previous.UsedPercent}}, points...)
	}
	points = quotaCycleReadings(points, store.QuotaReading{At: asOf, ResetAt: window.ResetAt,
		WindowSeconds: window.WindowSeconds, UsedPercent: window.UsedPercent})
	if len(points) == 0 || points[0].At > previous.AsOf {
		return false, nil
	}
	setQuotaEstimate(cost, 100, previous.TotalUSD, previous.BaseTotalUSD)
	cost.EstimateSource, cost.PreviousAt, cost.UnavailableReason = "history", previous.AsOf, ""
	return true, nil
}

func quotaEstimateMatchesCycle(previous *store.QuotaEstimate, window quota.Window, start, asOf int64) bool {
	return previous != nil && previous.ResetAt == window.ResetAt && previous.StartAt == start &&
		previous.AsOf >= start && previous.AsOf <= asOf && previous.AsOf < window.ResetAt &&
		previous.UsedPercent >= quotaEstimateFloor && previous.UsedPercent <= 100 &&
		previous.TotalUSD > 0 && !math.IsInf(previous.TotalUSD, 0) &&
		previous.BaseTotalUSD >= 0 && !math.IsInf(previous.BaseTotalUSD, 0)
}

func setQuotaEstimate(cost *quotaWindowCost, used, total, base float64) {
	remaining := total * (100 - used) / 100
	cost.EstimatedTotalUSD, cost.EstimatedRemainingUSD = &total, &remaining
	if math.Abs(total-base) > 1e-9 {
		remainingBase := base * (100 - used) / 100
		cost.EstimatedBaseTotalUSD, cost.EstimatedBaseRemainingUSD = &base, &remainingBase
	}
}

// The last complete estimate survives a reset while the new window has not
// accumulated enough usage. A different reset distinguishes it from an earlier
// reading in the same window, including small clock jitter from the provider.
func (s *Server) carryQuotaEstimate(ctx context.Context, accountID int64, window quota.Window, cost *quotaWindowCost) {
	previous, err := s.quotaEstimate(ctx, accountID, window.LimitID, window.Role)
	if err != nil {
		cost.UnavailableReason = "query_failed"
		return
	}
	if previous == nil || window.WindowSeconds <= 0 ||
		previous.ResetAt <= 0 || previous.AsOf <= 0 || previous.AsOf >= previous.ResetAt ||
		previous.TotalUSD <= 0 || math.IsNaN(previous.TotalUSD) || math.IsInf(previous.TotalUSD, 0) ||
		previous.BaseTotalUSD < 0 || math.IsNaN(previous.BaseTotalUSD) || math.IsInf(previous.BaseTotalUSD, 0) ||
		math.Abs(float64(window.ResetAt-previous.ResetAt-window.WindowSeconds*1000)) > float64(5*time.Minute/time.Millisecond) {
		return
	}
	setQuotaEstimate(cost, window.UsedPercent, previous.TotalUSD, previous.BaseTotalUSD)
	cost.EstimateSource, cost.PreviousAt, cost.UnavailableReason = "history", previous.AsOf, ""
}

func quotaHasPaidBalance(report *quota.Report) bool {
	if report == nil || report.Credits == nil {
		return false
	}
	credits := report.Credits
	if credits.Unlimited || !credits.HasCredits || credits.Balance == nil {
		return false
	}
	balance, err := strconv.ParseFloat(strings.TrimSpace(*credits.Balance), 64)
	return err == nil && !math.IsNaN(balance) && !math.IsInf(balance, 0) && balance > 0
}
