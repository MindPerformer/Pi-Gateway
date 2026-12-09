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
	if len(calls) == 0 {
		return false, nil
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
	for _, current := range windows {
		if current.LimitID != "codex" || math.IsNaN(current.UsedPercent) || math.IsInf(current.UsedPercent, 0) {
			continue
		}
		points, err := s.quotaReadings(ctx, accountID, current.LimitID, current.Role, asOf-quotaSpendHistory, asOf)
		if err != nil {
			return false, err
		}
		// A saved whole is also a known reading. This covers installations
		// upgraded with a prior estimate but no quota-reading history yet.
		previous, err := s.quotaEstimate(ctx, accountID, current.LimitID, current.Role)
		if err != nil {
			return false, err
		}
		if previous != nil && previous.AsOf <= asOf && !slices.ContainsFunc(points, func(p store.QuotaReading) bool { return p.At == previous.AsOf }) {
			points = append(points, store.QuotaReading{At: previous.AsOf, ResetAt: previous.ResetAt, UsedPercent: previous.UsedPercent})
			slices.SortFunc(points, func(a, b store.QuotaReading) int {
				if a.At < b.At {
					return -1
				}
				if a.At > b.At {
					return 1
				}
				return 0
			})
		}
		if len(points) == 0 || points[len(points)-1].At < asOf {
			points = append(points, store.QuotaReading{At: asOf, ResetAt: current.ResetAt, UsedPercent: current.UsedPercent})
		}
		for _, run := range quotaDryRuns(points) {
			// Seek to the dry interval instead of rescanning the whole window for
			// every historical exhaustion/refill cycle.
			start := sort.Search(len(calls), func(i int) bool { return calls[i].at >= run.lastLeft })
			for i := start; i < len(calls); i++ {
				call := calls[i]
				if run.refilled > 0 && call.at >= run.refilled {
					break
				}
				if run.lastLeft == 0 || call.answered && call.at >= run.firstDry {
					return true, nil
				}
			}
		}
	}
	return false, nil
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
