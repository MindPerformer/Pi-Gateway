package admin

import (
	"context"
	"math"
	"slices"
	"sort"

	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"
)

// Don't require either side of an unpriced request to explain a whole cycle.
// Use clean observed spends and movements on both sides, leaving dirty spans
// out of the fit. This is never recorded as an independently clean anchor.
func (s *Server) tryQuotaSpendAcrossGaps(ctx context.Context, accountID int64, window quota.Window, report *quota.Report, asOf int64, allowMinimum bool, cost *quotaWindowCost) {
	if window.LimitID != "codex" || window.UsedPercent >= 100 || report != nil && report.Error != "" {
		return
	}
	points, err := s.quotaReadings(ctx, accountID, window.LimitID, window.Role, cost.StartAt, asOf)
	if err != nil {
		cost.UnavailableReason = "query_failed"
		return
	}
	current := store.QuotaReading{At: asOf, ResetAt: window.ResetAt, WindowSeconds: window.WindowSeconds, UsedPercent: window.UsedPercent}
	points = cleanQuotaReadingSuffix(quotaCycleReadings(points, current), current)
	if quotaSpendReadingsWhy(points) != "" {
		return
	}
	var calls []quotaSpendCall
	usage, err := s.quotaUsage(ctx, accountID, store.UsageRange{Start: cost.StartAt, End: asOf}, asOf,
		func(call store.QuotaUsageCall) {
			calls = append(calls, quotaSpendCall{at: call.At, completed: call.CompletedAt, priced: call.Priced,
				cost: float64(call.CostMicros) / 1e6, base: float64(call.BaseCostMicros) / 1e6})
		})
	if err != nil {
		cost.UnavailableReason = "query_failed"
		return
	}
	if usage.FirstOwnAt == 0 {
		return
	}
	points = points[sort.Search(len(points), func(i int) bool { return points[i].At >= usage.FirstOwnAt }):]
	if quotaSpendReadingsWhy(points) != "" {
		return
	}
	slices.SortFunc(calls, func(a, b quotaSpendCall) int {
		if a.at < b.at {
			return -1
		}
		if a.at > b.at {
			return 1
		}
		return 0
	})
	excluded := uncertainQuotaIntervals(points, calls)
	if excluded == nil {
		return
	}
	estimate, _ := fitQuotaSpendMasked(points, calls, excluded)
	if estimate == nil {
		return
	}
	if !quotaEstimateCoversKnownUsage(cost, window.UsedPercent, estimate.total) {
		// The clean intervals established a rate, but it cannot explain the
		// already priced calls. In a covered, subscription-only cycle, show
		// the floor implied by the known spend and the highest possible used
		// share. Keep this previous failed-usage fallback out of the
		// newly admitted successful-but-unpriced path: there, a rate
		// contradicting known spend is insufficient to show a value.
		if allowMinimum && cost.UnavailableReason == "unpriced" && cost.Usage != nil &&
			window.UsedPercent >= quotaEstimateFloor && !quotaHasPaidBalance(report) {
			share := min(100, window.UsedPercent+1) / 100
			known := float64(cost.Usage.CostMicros) / 1e6
			base := float64(usage.BaseCostMicros) / 1e6
			cost.EstimateMinimum = &quotaEstimateMinimum{
				TotalUSD: known / share, RemainingUSD: known * (1 - share) / share,
				BaseTotalUSD: base / share, BaseRemainingUSD: base * (1 - share) / share,
			}
		}
		return
	}
	setQuotaEstimate(cost, window.UsedPercent, estimate.total, estimate.base)
	cost.EstimateSource, cost.EstimateMethod, cost.PreviousAt, cost.UnavailableReason = "current", "clean_delta", estimate.since, ""
}

// Don't join readings across even a small decrease, reset or paid interval.
func cleanQuotaReadingSuffix(points []store.QuotaReading, current store.QuotaReading) []store.QuotaReading {
	last := current
	for i := len(points) - 1; i >= 0; i-- {
		point := points[i]
		if point.ResetAt != current.ResetAt || point.WindowSeconds != current.WindowSeconds ||
			point.HasBalance || math.IsNaN(point.UsedPercent) || point.UsedPercent < 0 || point.UsedPercent > last.UsedPercent {
			return points[i+1:]
		}
		last = point
	}
	return points
}

// Mask usage that cannot be paired with one observed interval. Even priced
// calls crossing a reading cannot be assigned wholly to their start interval.
// Include the next observed rise: a flat integer reading can hide consumption
// that shows up at the next increase.
func uncertainQuotaIntervals(points []store.QuotaReading, calls []quotaSpendCall) []bool {
	n := len(points)
	nextRise, changes := make([]int, n), make([]int, n+1)
	next := n - 1
	for i := n - 1; i >= 0; i-- {
		nextRise[i] = next
		if i > 0 && points[i].UsedPercent > points[i-1].UsedPercent {
			next = i
		}
	}
	masked, start := false, 0
	// Calls are sorted by start time. A moving reading cursor avoids a
	// binary search for every normally settled request in a busy account.
	for _, call := range calls {
		end := max(call.at, call.completed)
		if end < points[0].At || call.at > points[n-1].At {
			continue
		}
		for points[start].At < call.at {
			start++
		}
		if call.priced && end <= points[start].At {
			continue
		}
		from := max(1, start)
		to := min(n-1, sort.Search(n, func(i int) bool { return points[i].At >= end }))
		changes[from]++
		changes[nextRise[max(from, to)]+1]--
		masked = true
	}
	if !masked {
		return nil
	}
	out, open := make([]bool, n), 0
	for i := 1; i < n; i++ {
		open += changes[i]
		out[i] = open > 0
	}
	return out
}
