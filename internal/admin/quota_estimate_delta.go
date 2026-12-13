package admin

import (
	"context"
	"math"
	"slices"
	"sort"
	"time"

	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"
)

const quotaSpendHistory = int64(45 * 24 * time.Hour / time.Millisecond)

type quotaSpendCall struct {
	at, completed, tokens int64
	cost, base            float64
	priced                bool
}

type quotaSpendEstimate struct {
	total, base float64
	since       int64
}

// When a gateway joined partway through a long cycle, paired quota readings
// can still explain the cost of a quota point. Match Magpie's window_spend
// gates rather than dividing a partial log by the entire used share.
func (s *Server) tryQuotaSpend(ctx context.Context, accountID int64, window quota.Window, report *quota.Report, asOf, now int64, cost *quotaWindowCost, expectedRefresh ...string) {
	s.tryQuotaSpendSince(ctx, accountID, window, report, asOf, now, 0, cost, expectedRefresh...)
}

func (s *Server) tryQuotaSpendSince(ctx context.Context, accountID int64, window quota.Window, report *quota.Report, asOf, now, after int64, cost *quotaWindowCost, expectedRefresh ...string) {
	// Short windows can use a strictly clean post-failure interval; leave
	// the original broader delta path restricted to long windows.
	if window.LimitID != "codex" || after == 0 && window.WindowSeconds > 0 && window.WindowSeconds <= 18000 ||
		asOf <= 0 || asOf > now || window.ResetAt > 0 && (window.ResetAt <= asOf || window.ResetAt <= now) ||
		math.IsNaN(window.UsedPercent) || math.IsInf(window.UsedPercent, 0) || window.UsedPercent < 0 || window.UsedPercent > 100 ||
		report != nil && report.Error != "" {
		return
	}
	if quotaHasPaidBalance(report) {
		cost.UnavailableReason = "credits"
		return
	}
	points, err := s.quotaReadings(ctx, accountID, window.LimitID, window.Role, asOf-quotaSpendHistory, asOf)
	if err != nil {
		cost.UnavailableReason = "query_failed"
		return
	}
	points = quotaCycleReadings(points, store.QuotaReading{At: asOf, ResetAt: window.ResetAt,
		WindowSeconds: window.WindowSeconds, UsedPercent: window.UsedPercent})
	// A stretch during which a separate credit purse was available cannot
	// establish the rate of included subscription usage.
	for i := len(points) - 1; i >= 0; i-- {
		if points[i].HasBalance {
			points = points[i+1:]
			break
		}
	}
	if after > 0 {
		// Start at a reading strictly after every unknown request has settled.
		// Drop any readings before a decline, even if smaller than reset jitter.
		for i := len(points) - 1; i >= 0; i-- {
			if points[i].At <= after || window.ResetAt > 0 && points[i].ResetAt != window.ResetAt ||
				i+1 < len(points) && points[i].UsedPercent > points[i+1].UsedPercent {
				points = points[i+1:]
				break
			}
		}
	}
	if quotaSpendReadingsWhy(points) != "" {
		return
	}
	var calls []quotaSpendCall
	var consumed []quotaConsumedCall
	usage, err := s.quotaUsage(ctx, accountID, store.UsageRange{Start: points[0].At, End: asOf}, asOf,
		func(call store.QuotaUsageCall) {
			consumed = append(consumed, quotaConsumedCall{at: call.At, answered: call.StatusCode < 400})
			calls = append(calls, quotaSpendCall{at: call.At, completed: call.CompletedAt, tokens: call.Tokens, cost: float64(call.CostMicros) / 1e6, base: float64(call.BaseCostMicros) / 1e6, priced: call.Priced})
		})
	if err != nil {
		cost.UnavailableReason = "query_failed"
		return
	}
	firstMixed, mixed, err := s.quotaFirstMixedCall(ctx, accountID, window, report, asOf, consumed)
	if err != nil {
		cost.UnavailableReason = "query_failed"
		return
	}
	if mixed {
		cost.UnavailableReason = "credits"
		points, calls = quotaSpendBefore(points, calls, firstMixed)
	}
	if after > 0 {
		// A call spanning a quota reading cannot safely explain that interval.
		// Reject this recovery, not the newer request's real usage record.
		for _, call := range calls {
			at := sort.Search(len(points), func(i int) bool { return points[i].At >= call.at })
			if at > 0 && at < len(points) && call.completed > points[at].At {
				return
			}
		}
	}
	estimate, _ := reckonQuotaSpend(points, calls, usage.FirstOwnAt)
	if estimate == nil || after > 0 && !quotaEstimateCoversKnownUsage(cost, window.UsedPercent, estimate.total) {
		return
	}
	setQuotaEstimate(cost, window.UsedPercent, estimate.total, estimate.base)
	cost.EstimateSource, cost.EstimateMethod, cost.UnavailableReason = "current", "delta", ""
	if after > 0 {
		cost.EstimateMethod, cost.PreviousAt = "clean_delta", estimate.since
	}
	if cost.Usage == nil {
		cost.Usage = &usage.Usage
		cost.StartAt = estimate.since
	}
	// Preserve a fully validated weekly fit through the next reset, but
	// never turn a clipped (potentially paid) or unknown-window fit into a hold.
	if after == 0 && !mixed && window.WindowSeconds == 604800 && window.UsedPercent >= quotaEstimateFloor && window.UsedPercent < 100 &&
		cost.StartAt == window.ResetAt-window.WindowSeconds*1000 && cost.StartAt > 0 &&
		len(expectedRefresh) > 0 && expectedRefresh[0] != "" {
		previous, err := s.quotaEstimate(ctx, accountID, window.LimitID, window.Role)
		// A fit must not overwrite a saved value for the same window.
		if err == nil && (previous == nil || previous.ResetAt < cost.StartAt+int64(5*time.Minute/time.Millisecond)) {
			s.persistQuotaEstimate(ctx, &store.QuotaEstimate{AccountID: accountID, LimitID: window.LimitID, Role: window.Role,
				StartAt: cost.StartAt, ResetAt: window.ResetAt, AsOf: asOf, UsedPercent: window.UsedPercent,
				TotalUSD: estimate.total, BaseTotalUSD: estimate.base, ExpectedRefreshToken: expectedRefresh[0]})
		}
	}
}

func quotaSpendBefore(points []store.QuotaReading, calls []quotaSpendCall, firstMixed int64) ([]store.QuotaReading, []quotaSpendCall) {
	end := slices.IndexFunc(points, func(p store.QuotaReading) bool { return p.At > firstMixed })
	if end >= 0 {
		points = points[:end]
	}
	if len(points) == 0 {
		return nil, nil
	}
	until := points[len(points)-1].At
	// A call that started before the last clean reading but was settled after
	// it cannot explain that reading's consumption either.
	calls = slices.DeleteFunc(calls, func(c quotaSpendCall) bool { return c.at >= until || c.completed > until })
	return points, calls
}

func quotaCycleReadings(points []store.QuotaReading, current store.QuotaReading) []store.QuotaReading {
	out := make([]store.QuotaReading, 0, len(points)+1)
	for _, p := range points {
		if p.At > current.At || p.ResetAt > 0 && p.ResetAt <= p.At {
			continue
		}
		out = append(out, p)
	}
	if len(out) == 0 || out[len(out)-1].At < current.At {
		out = append(out, current)
	}
	start := 0
	for i := 1; i < len(out); i++ {
		if quotaStartsNewCycle(out[i-1], out[i]) {
			start = i
		}
	}
	return out[start:]
}

func quotaStartsNewCycle(a, b store.QuotaReading) bool {
	if a.ResetAt == 0 && b.ResetAt == 0 {
		return a.UsedPercent-b.UsedPercent > 5
	}
	if a.ResetAt == 0 || b.ResetAt == 0 || a.ResetAt <= b.At {
		return true
	}
	const slack = int64(5 * time.Minute / time.Millisecond)
	moved, elapsed := b.ResetAt-a.ResetAt, b.At-a.At
	rolling := moved > 0 && math.Abs(float64(moved-elapsed)) <= float64(slack)
	if !rolling && math.Abs(float64(moved)) <= float64(slack) && a.UsedPercent-b.UsedPercent > 5 {
		return true
	}
	return moved > elapsed+slack || moved < -slack
}

func quotaSpendReadingsWhy(points []store.QuotaReading) string {
	if len(points) < 5 {
		return "few_readings"
	}
	var moved float64
	for i := 1; i < len(points); i++ {
		moved += max(0, points[i].UsedPercent-points[i-1].UsedPercent)
	}
	if moved < 10 {
		return "small_movement"
	}
	return ""
}

func reckonQuotaSpend(points []store.QuotaReading, calls []quotaSpendCall, firstOwn int64) (*quotaSpendEstimate, string) {
	if firstOwn == 0 {
		return nil, "no_usage"
	}
	first := slices.IndexFunc(points, func(p store.QuotaReading) bool { return p.At >= firstOwn })
	if first < 0 {
		points = nil
	} else {
		points = points[first:]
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
	estimate, why := fitQuotaSpend(points, calls)
	if why == "" || why == "no_usage" {
		return estimate, why
	}
	for _, b := range quotaSpendBreaks(points, calls) {
		if tail, no := fitQuotaSpend(points[b:], calls); no == "" {
			return tail, ""
		}
	}
	return nil, why
}

func quotaSpendBreaks(points []store.QuotaReading, calls []quotaSpendCall) []int {
	var out []int
	var cost float64
	var tokens int64
	k := 0
	for i := 1; i < len(points); i++ {
		from, to := points[i-1].At, points[i].At
		for k < len(calls) && calls[k].at <= from {
			k++
		}
		var c float64
		var tok int64
		for ; k < len(calls) && calls[k].at <= to; k++ {
			if calls[k].priced {
				c += calls[k].cost
				tok += calls[k].tokens
			}
		}
		if tok > 0 && c > 0 && tokens > 0 && cost > 0 {
			ratio := (c / float64(tok)) / (cost / float64(tokens))
			if ratio > 3 || ratio < 1.0/3 {
				if len(out) == 0 || out[len(out)-1] != i-1 {
					out = append(out, i-1)
				}
				cost, tokens = 0, 0
			}
		}
		cost += c
		tokens += tok
		if to-from > int64(24*time.Hour/time.Millisecond) && points[i].UsedPercent <= points[i-1].UsedPercent {
			out = append(out, i)
			cost, tokens = 0, 0
		}
	}
	return out
}

func fitQuotaSpend(points []store.QuotaReading, calls []quotaSpendCall) (*quotaSpendEstimate, string) {
	return fitQuotaSpendMasked(points, calls, nil)
}

func fitQuotaSpendMasked(points []store.QuotaReading, calls []quotaSpendCall, excluded []bool) (*quotaSpendEstimate, string) {
	if why := quotaSpendReadingsWhy(points); why != "" {
		return nil, why
	}
	var spent, baseSpent, used, outside, carry, carryBase float64
	var xs, ys []float64
	any, k := 0, 0
	for i := 1; i < len(points); i++ {
		from, to := points[i-1].At, points[i].At
		for k < len(calls) && calls[k].at <= from {
			k++
		}
		if excluded != nil && excluded[i] {
			// Neither known spend nor quota movement from a contaminated span
			// is evidence. Don't carry its buffered amount across the gap.
			carry, carryBase = 0, 0
			for k < len(calls) && calls[k].at <= to {
				k++
			}
			continue
		}
		cost, base := carry, carryBase
		for ; k < len(calls) && calls[k].at <= to; k++ {
			if !calls[k].priced {
				return nil, "unpriced"
			}
			cost += calls[k].cost
			base += calls[k].base
			any++
		}
		fell := points[i].UsedPercent - points[i-1].UsedPercent
		switch {
		case fell > 0 && cost > 0:
			spent += cost
			baseSpent += base
			used += fell
			carry, carryBase = 0, 0
			xs, ys = append(xs, spent), append(ys, used)
		case fell > 0:
			outside += fell
		case cost > 0:
			carry, carryBase = cost, base
		}
	}
	switch moved := used + outside; {
	case any == 0:
		return nil, "no_usage"
	case moved < 10:
		return nil, "small_movement"
	case outside > 0.2*moved:
		return nil, "outside_usage"
	case len(xs) < 3:
		return nil, "few_stretches"
	}
	whole := 100 * spent / used
	var sxy, sxx, sy float64
	for i := range xs {
		sxy += xs[i] * ys[i]
		sxx += xs[i] * xs[i]
		sy += ys[i]
	}
	slope, mean := sxy/sxx, sy/float64(len(ys))
	var residual, total float64
	for i := range xs {
		residual += (ys[i] - slope*xs[i]) * (ys[i] - slope*xs[i])
		total += (ys[i] - mean) * (ys[i] - mean)
	}
	r2 := 1.0
	if total > 0 {
		r2 = 1 - residual/total
	}
	if r2 < 0.85 || slope <= 0 || math.Abs(100/slope-whole) > 0.3*whole || math.IsNaN(whole) || math.IsInf(whole, 0) {
		return nil, "unsteady"
	}
	return &quotaSpendEstimate{total: whole, base: 100 * baseSpent / used, since: points[0].At}, ""
}

// Existing installations may have full evidence of a previous weekly fit but
// no saved estimate. Reconstruct only the adjacent cycle, using the same fit
// and paid-usage checks. Do not infer a whole from the new cycle's rounded 3%.
func (s *Server) tryPreviousWeeklySpend(ctx context.Context, accountID int64, window quota.Window, report *quota.Report, asOf int64, cost *quotaWindowCost) {
	if window.LimitID != "codex" || window.WindowSeconds != 604800 || asOf < cost.StartAt || quotaHasPaidBalance(report) {
		return
	}
	const slack = int64(5 * time.Minute / time.Millisecond)
	since, until := cost.StartAt-window.WindowSeconds*1000-slack, min(asOf, cost.StartAt+slack)
	points, err := s.quotaReadings(ctx, accountID, window.LimitID, window.Role, since, until)
	if err != nil {
		cost.UnavailableReason = "query_failed"
		return
	}
	if len(points) == 0 {
		return
	}
	// Codex exposes exactly two slots. Use the recorded sibling even if
	// that slot is absent from today's report; a dry historical bucket
	// still constrains which calls can value the subscription.
	siblingRole := quota.RolePrimary
	if window.Role == quota.RolePrimary {
		siblingRole = quota.RoleSecondary
	}
	sibling, err := s.quotaReadings(ctx, accountID, window.LimitID, siblingRole, since, until)
	if err != nil {
		cost.UnavailableReason = "query_failed"
		return
	}
	siblingExpected := len(sibling) > 0
	if report != nil && slices.ContainsFunc(report.Windows, func(w quota.Window) bool {
		return w.LimitID == window.LimitID && w.Role == siblingRole
	}) {
		siblingExpected = true
	}
	pairs := make(map[int64]store.QuotaReading, len(sibling))
	for _, p := range sibling {
		pairs[p.At] = p
	}
	var anchor store.QuotaReading
	var paired store.QuotaReading
	for i := len(points) - 1; i >= 0; i-- {
		p := points[i]
		if p.WindowSeconds != window.WindowSeconds || p.At >= p.ResetAt || p.ResetAt > asOf ||
			p.UsedPercent < quotaEstimateFloor || p.UsedPercent >= 100 || p.HasBalance ||
			math.Abs(float64(p.ResetAt-cost.StartAt)) > float64(slack) {
			continue
		}
		other, matched := pairs[p.At]
		// Readings are deduplicated independently. Fall back to a coherent
		// older snapshot rather than mixing readings across a reset.
		if siblingExpected && (!matched || other.HasBalance || other.ResetAt > 0 && other.ResetAt <= other.At) {
			continue
		}
		anchor, paired = p, other
		break
	}
	if anchor.At == 0 {
		return
	}
	prior := window
	prior.ResetAt, prior.UsedPercent = anchor.ResetAt, anchor.UsedPercent
	historical := &quota.Report{FetchedAt: anchor.At, Windows: []quota.Window{prior}}
	if siblingExpected {
		historical.Windows = append(historical.Windows, quota.Window{
			LimitID: window.LimitID, Role: siblingRole, ResetAt: paired.ResetAt,
			UsedPercent: paired.UsedPercent, WindowSeconds: paired.WindowSeconds,
		})
	}
	var fit quotaWindowCost
	s.tryQuotaSpend(ctx, accountID, prior, historical, anchor.At, anchor.At, &fit)
	if fit.EstimatedTotalUSD == nil {
		if fit.UnavailableReason == "query_failed" {
			cost.UnavailableReason = "query_failed"
		}
		return
	}
	base := *fit.EstimatedTotalUSD
	if fit.EstimatedBaseTotalUSD != nil {
		base = *fit.EstimatedBaseTotalUSD
	}
	setQuotaEstimate(cost, window.UsedPercent, *fit.EstimatedTotalUSD, base)
	cost.EstimateSource, cost.EstimateMethod, cost.PreviousAt, cost.UnavailableReason = "history", "delta", anchor.At, ""
}
