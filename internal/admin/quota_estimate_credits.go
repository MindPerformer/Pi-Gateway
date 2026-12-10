package admin

import (
	"cmp"
	"context"
	"math"
	"slices"
	"sort"

	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"
)

type quotaConsumedCall struct {
	at       int64
	answered bool
}

type quotaDryRun struct {
	lastLeft, firstDry, refilled int64
}

// All Codex windows share these calls. A call answered after a dry reading
// may have used credits even when another window has since reset. With no
// earlier reading showing any quota left, the beginning of the dry run is
// unknown and its calls cannot establish included subscription capacity.
func (s *Server) quotaPaidAfterExhaustion(ctx context.Context, accountID int64, window quota.Window, report *quota.Report, asOf int64, calls []quotaConsumedCall) (bool, error) {
	_, mixed, err := s.quotaFirstMixedCall(ctx, accountID, window, report, asOf, calls)
	return mixed, err
}

// Keep the first affected call, so a later exhausted stretch does not discard
// a usable earlier stretch of the same cycle. The cutoff is shared by all
// Codex windows because they draw from the same subscription usage.
func (s *Server) quotaFirstMixedCall(ctx context.Context, accountID int64, window quota.Window, report *quota.Report, asOf int64, calls []quotaConsumedCall) (int64, bool, error) {
	if len(calls) == 0 {
		return 0, false, nil
	}
	// The indexed snapshot is ordered; the uncached SQL path has no
	// ordering contract. Do not mutate the caller's slice when sorting it.
	byTime := func(a, b quotaConsumedCall) int { return cmp.Compare(a.at, b.at) }
	if !slices.IsSortedFunc(calls, byTime) {
		calls = slices.Clone(calls)
		slices.SortFunc(calls, byTime)
	}
	windows := []quota.Window{window}
	if report != nil {
		windows = report.Windows
	}
	var first int64
	var mixed bool
	for _, current := range windows {
		if current.LimitID != "codex" || math.IsNaN(current.UsedPercent) || math.IsInf(current.UsedPercent, 0) {
			continue
		}
		at, found, err := s.quotaWindowMixedCall(ctx, accountID, current, asOf, calls)
		if err != nil {
			return 0, false, err
		}
		if found && (!mixed || at < first) {
			first, mixed = at, true
		}
	}
	return first, mixed, nil
}

func (s *Server) quotaWindowMixedCall(ctx context.Context, accountID int64, window quota.Window, asOf int64, calls []quotaConsumedCall) (int64, bool, error) {
	points, err := s.quotaCreditReadings(ctx, accountID, window, asOf)
	if err != nil {
		return 0, false, err
	}
	// Dry runs are chronological, so the first matching run also contains
	// this window's earliest affected call.
	for _, run := range quotaDryRuns(points) {
		if at, found := quotaDryCall(calls, run); found {
			return at, true, nil
		}
	}
	return 0, false, nil
}

func (s *Server) quotaCreditReadings(ctx context.Context, accountID int64, window quota.Window, asOf int64) ([]store.QuotaReading, error) {
	points, err := s.quotaReadings(ctx, accountID, window.LimitID, window.Role, asOf-quotaSpendHistory, asOf)
	if err != nil {
		return nil, err
	}
	// A saved whole is also a known reading. This covers installations
	// upgraded with a prior estimate but no quota-reading history yet.
	previous, err := s.quotaEstimate(ctx, accountID, window.LimitID, window.Role)
	if err != nil {
		return nil, err
	}
	if previous != nil && previous.AsOf <= asOf && !slices.ContainsFunc(points, func(p store.QuotaReading) bool { return p.At == previous.AsOf }) {
		points = append(points, store.QuotaReading{At: previous.AsOf, ResetAt: previous.ResetAt, UsedPercent: previous.UsedPercent})
		slices.SortFunc(points, func(a, b store.QuotaReading) int { return cmp.Compare(a.At, b.At) })
	}
	if len(points) == 0 || points[len(points)-1].At < asOf {
		points = append(points, store.QuotaReading{At: asOf, ResetAt: window.ResetAt, UsedPercent: window.UsedPercent})
	}
	return points, nil
}

func quotaDryCall(calls []quotaConsumedCall, run quotaDryRun) (int64, bool) {
	// Seek to the dry interval instead of rescanning the whole window for
	// every historical exhaustion/refill cycle.
	from := run.firstDry
	if run.lastLeft == 0 {
		from = 0
	}
	start := sort.Search(len(calls), func(i int) bool { return calls[i].at >= from })
	for _, call := range calls[start:] {
		if run.refilled > 0 && call.at >= run.refilled {
			break
		}
		if run.lastLeft == 0 || call.answered {
			return call.at, true
		}
	}
	return 0, false
}

func quotaDryRuns(points []store.QuotaReading) []quotaDryRun {
	var out []quotaDryRun
	var run *quotaDryRun
	var lastLeft int64
	for _, p := range points {
		if run != nil && run.refilled > 0 && p.At >= run.refilled {
			out = append(out, *run)
			lastLeft = run.refilled
			run = nil
		}
		if p.UsedPercent >= 100 && p.ResetAt > 0 && p.ResetAt <= p.At {
			continue
		}
		switch {
		case p.UsedPercent < 100 && run != nil:
			run.refilled = p.At
			out = append(out, *run)
			run, lastLeft = nil, p.At
		case p.UsedPercent < 100:
			lastLeft = p.At
		case run == nil:
			run = &quotaDryRun{lastLeft: lastLeft, firstDry: p.At}
		}
		if run != nil && p.ResetAt > 0 {
			run.refilled = p.ResetAt
		}
	}
	if run != nil {
		out = append(out, *run)
	}
	return out
}
