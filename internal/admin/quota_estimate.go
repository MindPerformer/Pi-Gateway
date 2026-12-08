package admin

import (
	"context"
	"math"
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
	snapshot := s.quotaPriceSnapshot()
	var calls []quotaConsumedCall
	usage, err := s.store.AccountQuotaUsage(ctx, accountID, store.UsageRange{Start: cost.StartAt, End: asOf}, asOf,
		func(record store.UsageRecord) (int64, int64, bool) {
			calls = append(calls, quotaConsumedCall{at: record.StartedAt, answered: record.StatusCode < 400})
			return quotaRecordPrice(snapshot, record)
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
		case usage.Usage.UnpricedRequests > 0 || usage.Usage.CostMicros <= 0:
			cost.UnavailableReason = "unpriced"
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
			if saveErr := s.store.SaveQuotaEstimate(ctx, estimate); saveErr != nil && s.logger != nil {
				s.logger.Warn("saving quota estimate", "account_id", accountID, "error", saveErr)
			}
		}
	}
	if cost.UnavailableReason == "low_usage" || cost.UnavailableReason == "no_usage" {
		s.carryQuotaEstimate(ctx, accountID, window, &cost)
	}
	if cost.UnavailableReason == "incomplete_history" {
		s.tryQuotaSpend(ctx, accountID, window, report, asOf, now, &cost)
	}
	return cost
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
	previous, err := s.store.GetQuotaEstimate(ctx, accountID, window.LimitID, window.Role)
	if err != nil {
		cost.UnavailableReason = "query_failed"
		return
	}
	if previous == nil || window.ResetAt-previous.ResetAt <= max(int64(time.Minute/time.Millisecond), window.WindowSeconds*500) {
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
