package admin

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"
)

func quotaSpendSeries(used, spent []float64) ([]store.QuotaReading, []quotaSpendCall) {
	const start int64 = 1_800_000_000_000
	const hour = int64(time.Hour / time.Millisecond)
	var points []store.QuotaReading
	var calls []quotaSpendCall
	for i, amount := range used {
		points = append(points, store.QuotaReading{At: start + int64(i)*hour, UsedPercent: amount, ResetAt: start + 30*24*hour})
	}
	for i, amount := range spent {
		if amount > 0 {
			calls = append(calls, quotaSpendCall{at: start + int64(i)*hour + hour/2, cost: amount, base: amount / 2, tokens: 100000, priced: true})
		}
	}
	return points, calls
}

func TestQuotaSpendUsesMatchedMovementAndDelayedReadings(t *testing.T) {
	for _, tc := range []struct {
		name        string
		used, spent []float64
	}{
		{"external movement excluded", []float64{20, 30, 40, 42, 52, 62, 70}, []float64{2, 2, 0, 2, 2, 1.6}},
		{"delayed percentage carries spend", []float64{20, 20, 30, 40, 50, 60}, []float64{2, 0, 2, 2, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			points, calls := quotaSpendSeries(tc.used, tc.spent)
			got, why := reckonQuotaSpend(points, calls, points[0].At-1)
			if why != "" || got == nil || math.Abs(got.total-20) > 1e-9 || math.Abs(got.base-10) > 1e-9 || got.since != points[0].At {
				t.Fatalf("estimate=%+v, reason=%q", got, why)
			}
		})
	}
}

func TestQuotaSpendRejectsWeakOrIncompleteEvidence(t *testing.T) {
	for _, tc := range []struct {
		name              string
		used, spent       []float64
		unpriced, lateLog bool
		want              string
	}{
		{"four readings", []float64{0, 10, 20, 30}, []float64{2, 2, 2}, false, false, "few_readings"},
		{"small movement", []float64{0, 1, 2, 3, 4}, []float64{1, 1, 1, 1}, false, false, "small_movement"},
		{"outside consumption", []float64{0, 10, 20, 30, 45}, []float64{2, 2, 2, 0}, false, false, "outside_usage"},
		{"unsteady spend", []float64{0, 10, 20, 30, 40}, []float64{1, 1, 1, 10}, false, false, "unsteady"},
		{"two matched stretches", []float64{0, 20, 40, 40.5, 40.8, 41}, []float64{4, 4, 0, 0, 0}, false, false, "few_stretches"},
		{"no routed usage", []float64{0, 10, 20, 30, 40}, nil, false, false, "no_usage"},
		{"unknown price", []float64{0, 10, 20, 30, 40}, []float64{2, 2, 2, 2}, true, false, "unpriced"},
		{"readings before retained log", []float64{0, 10, 20, 30, 40}, []float64{2, 2, 2, 2}, false, true, "few_readings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			points, calls := quotaSpendSeries(tc.used, tc.spent)
			first := points[0].At - 1
			if tc.unpriced {
				calls[1].priced = false
			}
			if tc.lateLog {
				first = points[1].At + 1
			}
			got, why := reckonQuotaSpend(points, calls, first)
			if got != nil || why != tc.want {
				t.Fatalf("estimate=%+v, reason=%q, want=%q", got, why, tc.want)
			}
		})
	}
}

func TestQuotaSpendRefitsAfterPriceRegimeChange(t *testing.T) {
	points, calls := quotaSpendSeries([]float64{0, 10, 20, 20, 25, 30, 35, 40}, []float64{1, 1, 0, 3, 3, 3, 3})
	// The later calls cost six times as much per token; the new rate is
	// allowed to explain only the suffix that has enough observations.
	for i := 2; i < len(calls); i++ {
		calls[i].tokens = 50000
	}
	got, why := reckonQuotaSpend(points, calls, points[0].At-1)
	if got == nil || why != "" || math.Abs(got.total-60) > 1e-9 || got.since != points[3].At {
		t.Fatalf("regime estimate=%+v, reason=%q", got, why)
	}
	// The same restart is possible after an idle day, without a price change.
	points, calls = quotaSpendSeries([]float64{0, 10, 20, 20, 25, 30, 35, 40}, []float64{1, 1, 0, 3, 3, 3, 3})
	const gap = int64(25 * time.Hour / time.Millisecond)
	for i := 3; i < len(points); i++ {
		points[i].At += gap
	}
	for i := 2; i < len(calls); i++ {
		calls[i].at += gap
	}
	got, why = reckonQuotaSpend(points, calls, points[0].At-1)
	if got == nil || why != "" || math.Abs(got.total-60) > 1e-9 || got.since != points[3].At {
		t.Fatalf("idle estimate=%+v, reason=%q", got, why)
	}
}

func TestQuotaSpendDoesNotCrossReset(t *testing.T) {
	points, _ := quotaSpendSeries([]float64{20, 30, 40, 50, 60}, nil)
	current := store.QuotaReading{At: points[4].At + 1000, ResetAt: points[4].ResetAt + 604800000, UsedPercent: 2}
	got := quotaCycleReadings(points, current)
	if len(got) != 1 || got[0] != current {
		t.Fatalf("crossed reset: %+v", got)
	}
	current.ResetAt = points[4].ResetAt
	got = quotaCycleReadings(points, current)
	if len(got) != 1 {
		t.Fatalf("crossed quota refill: %+v", got)
	}
}

func TestQuotaCostFitsIncompleteWeeklyHistory(t *testing.T) {
	const start int64 = 1_800_000_000_000
	const hour = int64(time.Hour / time.Millisecond)
	for _, tc := range []struct {
		name    string
		seconds int64
		want    bool
	}{
		{"weekly", 604800, true},
		{"unknown span", 0, true},
		{"short rolling", 18000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newAdminTestStore(t)
			seedAccountCost(t, db, accountCostSeed{accountID: 2, start: start - 1, completed: start, cost: ptr(10), outcome: "succeeded", sent: "sent"})
			reset := start + 6*24*hour
			if tc.seconds == 18000 {
				reset = start + 4*hour + 1000
			}
			window := quota.Window{LimitID: "codex", Role: "secondary", WindowSeconds: tc.seconds, ResetAt: reset}
			for i := 0; i < 5; i++ {
				window.UsedPercent = 20 + float64(i)*5
				at := start + int64(i)*hour
				data, err := json.Marshal(map[string]any{"report": quota.Report{FetchedAt: at, Windows: []quota.Window{window}}})
				if err != nil {
					t.Fatal(err)
				}
				if err := db.RecordQuotaSnapshotJSON(t.Context(), 1, string(data)); err != nil {
					t.Fatal(err)
				}
				if i < 4 {
					seedAccountCost(t, db, accountCostSeed{accountID: 1, start: at + hour/2, completed: at + hour/2 + 1, cost: ptr(1000000), outcome: "succeeded", sent: "sent"})
				}
			}
			s := &Server{store: db}
			got := s.buildQuotaWindowCost(t.Context(), 1, window, start+4*hour, start+4*hour)
			if !tc.want {
				// No historical fit for a short window; use the same
				// observed-ratio fallback as sparse weekly windows.
				assertObservedQuotaRatio(t, got, 4_000_000, window.UsedPercent)
				return
			}
			if got.UnavailableReason != "" || got.EstimatedTotalUSD == nil || *got.EstimatedTotalUSD != 20 || got.EstimatedRemainingUSD == nil || *got.EstimatedRemainingUSD != 12 || got.EstimateMethod != "delta" || got.EstimateSource != "current" {
				t.Fatalf("partial weekly history estimate=%+v", got)
			}
			previous, err := db.GetQuotaEstimate(t.Context(), 1, "codex", "secondary")
			if err != nil || previous != nil {
				t.Fatalf("delta estimate persisted as a carry: %+v, %v", previous, err)
			}
		})
	}
}
