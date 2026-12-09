package admin

import (
	"testing"

	"pi-gateway/internal/quota"
)

func TestQuotaCostSeparatelyReportedCreditsBalance(t *testing.T) {
	const start int64 = 1_800_000_000_000
	for _, tc := range []struct {
		name, balance          string
		has, unlimited, blocks bool
	}{
		{"finite positive balance", "12", true, false, true},
		{"spent balance", "0", true, false, false},
		{"credits not held", "12", false, false, false},
		{"unlimited has no separate finite balance", "", true, true, false},
		{"unreadable has no separate finite balance", "lots", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newAdminTestStore(t)
			seedAccountCost(t, db, accountCostSeed{accountID: 1, start: start, completed: start + 1, cost: ptr(1000000), outcome: "succeeded", sent: "sent"})
			window := quota.Window{LimitID: "codex", Role: "primary", UsedPercent: 25, ResetAt: start + 18000000, WindowSeconds: 18000}
			report := &quota.Report{Windows: []quota.Window{window}, Credits: &quota.Credits{HasCredits: tc.has, Unlimited: tc.unlimited, Balance: &tc.balance}}
			s := &Server{store: db}
			got := s.buildQuotaWindowCostForReport(t.Context(), 1, window, report, start+1000, start+1000)
			if (got.UnavailableReason == "credits") != tc.blocks || (got.EstimatedTotalUSD == nil) != tc.blocks {
				t.Fatalf("credit balance estimation = %+v", got)
			}
		})
	}
}

func TestQuotaCreditsUseDryHistoryEvenWithoutSavedEstimate(t *testing.T) {
	const start int64 = 1_800_000_000_000
	for _, tc := range []struct {
		name                  string
		knownLeft             bool
		callAt, readAt, reset int64
		currentUsed           float64
		want                  bool
	}{
		{"first observed window already dry", false, start + 100, start + 1000, start + 10000, 100, true},
		{"last call used the remaining included quota", true, start + 100, start + 1000, start + 10000, 100, false},
		{"answered after dry reading", true, start + 1100, start + 2000, start + 10000, 100, true},
		{"paid call remains mixed after refill", true, start + 1100, start + 20000, start + 10000, 25, true},
		{"known reset ends dry interval", true, start + 10100, start + 20000, start + 10000, 25, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newAdminTestStore(t)
			short := quota.Window{LimitID: "codex", Role: "primary", UsedPercent: 25, ResetAt: tc.reset, WindowSeconds: 18000}
			if tc.knownLeft {
				seedQuotaReading(t, db, 1, start-1, short)
			}
			short.UsedPercent = 100
			seedQuotaReading(t, db, 1, start+1000, short)
			short.UsedPercent = tc.currentUsed
			if tc.readAt >= tc.reset {
				short.ResetAt += 18000000
			}
			weekly := quota.Window{LimitID: "codex", Role: "secondary", UsedPercent: 25, ResetAt: start + 604800000, WindowSeconds: 604800}
			s := &Server{store: db}
			got, err := s.quotaPaidAfterExhaustion(t.Context(), 1, weekly, &quota.Report{Windows: []quota.Window{short, weekly}}, tc.readAt,
				[]quotaConsumedCall{{at: tc.callAt, answered: true}})
			if err != nil || got != tc.want {
				t.Fatalf("credits mixed=%v, error=%v, want=%v", got, err, tc.want)
			}
		})
	}
}

func TestQuotaCreditsAcceptUnorderedCalls(t *testing.T) {
	const start int64 = 1_800_000_000_000
	db := newAdminTestStore(t)
	short := quota.Window{LimitID: "codex", Role: "primary", UsedPercent: 25, ResetAt: start + 10000, WindowSeconds: 18000}
	seedQuotaReading(t, db, 1, start, short)
	short.UsedPercent = 100
	seedQuotaReading(t, db, 1, start+1000, short)
	short.UsedPercent = 25
	short.ResetAt += 18000000
	s := &Server{store: db}
	calls := []quotaConsumedCall{
		{at: start + 15000, answered: true},
		{at: start + 1100, answered: true},
		{at: start - 1, answered: true},
	}
	got, err := s.quotaPaidAfterExhaustion(t.Context(), 1, short, &quota.Report{Windows: []quota.Window{short}}, start+20000, calls)
	if err != nil || !got {
		t.Fatalf("unordered calls lost exhausted quota usage: got=%v err=%v", got, err)
	}
	if calls[0].at != start+15000 {
		t.Fatal("credit calculation modified caller's order")
	}
}
