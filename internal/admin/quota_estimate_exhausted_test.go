package admin

import (
	"context"
	"testing"
	"time"

	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"
)

type exhaustedTailCase struct {
	name        string
	late, zero  bool
	cachedOnly  bool
	unknownTail bool
}

func TestQuotaCostKeepsCleanDeltaAfterExhaustion(t *testing.T) {
	for _, cached := range []bool{false, true} {
		for _, tc := range []exhaustedTailCase{
			{name: "billable after exhaustion"},
			{name: "inflight at last clean reading", late: true},
			{name: "unknown post-exhaustion usage", unknownTail: true},
			{name: "zero-token success after exhaustion", zero: true},
			{name: "cache-only success after exhaustion", cachedOnly: true},
		} {
			t.Run(tc.name+map[bool]string{false: "/sql", true: "/snapshot"}[cached], func(t *testing.T) {
				db := newAdminTestStore(t)
				window, asOf := seedExhaustedDelta(t, db, 5, -1)
				wantUsage, wantUnpriced := seedExhaustedTail(t, db, asOf, tc)
				s := &Server{store: db}
				ctx := quotaExhaustedQueryContext(t, s, cached)
				got := s.buildQuotaWindowCostForReport(ctx, 1, window, &quota.Report{Windows: []quota.Window{window}}, asOf, asOf)
				if got.EstimatedTotalUSD == nil || *got.EstimatedTotalUSD != 10 || got.EstimatedRemainingUSD == nil || *got.EstimatedRemainingUSD != 0 ||
					got.EstimateMethod != "delta" || got.EstimateSource != "current" || got.UnavailableReason != "" {
					t.Fatalf("clean pre-exhaustion estimate disappeared: %+v", got)
				}
				if got.Usage == nil || got.Usage.CostMicros != wantUsage || got.Usage.UnpricedRequests != wantUnpriced {
					t.Fatalf("recorded usage was truncated with the fit: got=%+v want cost=%d unpriced=%d", got.Usage, wantUsage, wantUnpriced)
				}
			})
		}
	}
}

func seedExhaustedTail(t *testing.T, db *store.Store, asOf int64, tc exhaustedTailCase) (int64, int64) {
	t.Helper()
	const hour = int64(time.Hour / time.Millisecond)
	firstDry := asOf - hour
	usage, unpriced := int64(8_000_000), int64(0)
	if tc.zero || tc.cachedOnly {
		input := int64(0)
		if tc.cachedOnly {
			input = 100000
		}
		seedQuotaCall(t, db, store.UsageRecord{AccountID: 1, Model: "gpt-6-sol", StartedAt: firstDry + hour/2, CompletedAt: firstDry + hour/2 + 1,
			Outcome: "succeeded", UpstreamSendState: "sent", StatusCode: 200, InputTokens: &input, CachedTokens: &input, OutputTokens: ptr(0)})
	} else {
		cost := ptr(99_000_000)
		if tc.unknownTail {
			cost, unpriced = nil, 1
		} else {
			usage += *cost
		}
		seedAccountCost(t, db, accountCostSeed{accountID: 1, start: firstDry + hour/2, completed: firstDry + hour/2 + 1, cost: cost, outcome: "succeeded", sent: "sent"})
	}
	if tc.late {
		seedAccountCost(t, db, accountCostSeed{accountID: 1, start: firstDry - 1, completed: firstDry + 1, cost: ptr(50_000_000), outcome: "succeeded", sent: "sent"})
		usage += 50_000_000
	}
	return usage, unpriced
}

func TestQuotaCostExhaustedDeltaStillRequiresCleanEvidence(t *testing.T) {
	for _, tc := range []struct {
		name       string
		readings   int
		unknown    int
		balance    bool
		otherDry   bool
		resetCycle bool
	}{
		{name: "too few clean readings", readings: 3, unknown: -1},
		{name: "unknown price in clean stretch", readings: 5, unknown: 2},
		{name: "current separate credit balance", readings: 5, unknown: -1, balance: true},
		{name: "another window exhausted earlier", readings: 5, unknown: -1, otherDry: true},
		{name: "prior cycle cannot supply the fit", readings: 5, unknown: -1, resetCycle: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newAdminTestStore(t)
			window, asOf := seedExhaustedDelta(t, db, tc.readings, tc.unknown)
			const hour = int64(time.Hour / time.Millisecond)
			seedAccountCost(t, db, accountCostSeed{accountID: 1, start: asOf - hour/2, completed: asOf - hour/2 + 1, cost: ptr(99_000_000), outcome: "succeeded", sent: "sent"})
			report := &quota.Report{Windows: []quota.Window{window}}
			if tc.balance {
				balance := "1"
				report.Credits = &quota.Credits{HasCredits: true, Balance: &balance}
			}
			if tc.otherDry {
				short := quota.Window{LimitID: "codex", Role: "primary", WindowSeconds: 18000, ResetAt: asOf + hour, UsedPercent: 25}
				seedQuotaReading(t, db, 1, asOf-5*hour, short)
				short.UsedPercent = 100
				seedQuotaReading(t, db, 1, asOf-3*hour, short)
				report.Windows = append(report.Windows, short)
			}
			if tc.resetCycle {
				window.ResetAt += 604800000
				asOf += 604800000
				report.Windows[0] = window
			}
			s := &Server{store: db}
			got := s.buildQuotaWindowCostForReport(t.Context(), 1, window, report, asOf, asOf)
			if got.EstimatedTotalUSD != nil || got.EstimatedRemainingUSD != nil || got.UnavailableReason == "" {
				t.Fatalf("incomplete or mixed evidence produced an estimate: %+v", got)
			}
		})
	}
}

func TestQuotaCostCarriesExhaustedSameCycleEstimate(t *testing.T) {
	for _, seconds := range []int64{18000, 604800} {
		for _, used := range []float64{25, 100} {
			t.Run(time.Duration(seconds*int64(time.Second)).String()+"/"+map[float64]string{25: "before_exhaustion", 100: "at_exhaustion"}[used], func(t *testing.T) {
				db := newAdminTestStore(t)
				window, previous, asOf := seedSameCycleExhaustion(t, db, seconds, used)
				if err := db.SaveQuotaEstimate(t.Context(), previous); err != nil {
					t.Fatal(err)
				}
				s := &Server{store: db}
				got := s.buildQuotaWindowCost(t.Context(), 1, window, asOf, asOf)
				assertExhaustedHistoricalValue(t, got, previous)
				assertExhaustedEstimateUnchanged(t, db, previous)
			})
		}
	}
}

func assertExhaustedHistoricalValue(t *testing.T, got quotaWindowCost, previous *store.QuotaEstimate) {
	t.Helper()
	if got.EstimatedTotalUSD == nil || *got.EstimatedTotalUSD != previous.TotalUSD || got.EstimatedRemainingUSD == nil || *got.EstimatedRemainingUSD != 0 ||
		got.EstimatedBaseTotalUSD == nil || *got.EstimatedBaseTotalUSD != previous.BaseTotalUSD || got.EstimatedBaseRemainingUSD == nil || *got.EstimatedBaseRemainingUSD != 0 {
		t.Fatalf("exhausted estimate changed: %+v", got)
	}
	if got.EstimateSource != "history" || got.PreviousAt != previous.AsOf || got.UnavailableReason != "" || got.Usage == nil || got.Usage.CostMicros != 2000000 {
		t.Fatalf("exhausted estimate lost its origin or current usage: %+v", got)
	}
}

func assertExhaustedEstimateUnchanged(t *testing.T, db *store.Store, previous *store.QuotaEstimate) {
	t.Helper()
	saved, err := db.GetQuotaEstimate(t.Context(), previous.AccountID, previous.LimitID, previous.Role)
	if err != nil || saved == nil || saved.AsOf != previous.AsOf || saved.TotalUSD != previous.TotalUSD {
		t.Fatalf("reuse overwrote the valid estimate: %+v error=%v", saved, err)
	}
}

func TestQuotaCostDoesNotCarryInvalidExhaustedEstimate(t *testing.T) {
	for _, name := range []string{"different reset", "different start", "future reading", "manual reset", "another account", "positive credit balance"} {
		t.Run(name, func(t *testing.T) {
			db := newAdminTestStore(t)
			window, previous, asOf := seedSameCycleExhaustion(t, db, 18000, 25)
			report := &quota.Report{Windows: []quota.Window{window}}
			switch name {
			case "different reset":
				previous.ResetAt--
			case "different start":
				previous.StartAt--
			case "future reading":
				previous.AsOf = asOf + 1
			case "manual reset":
				reset := window
				reset.UsedPercent = 0
				seedQuotaReading(t, db, 1, asOf-700, reset)
			case "another account":
				previous.AccountID = 2
			case "positive credit balance":
				balance := "1"
				report.Credits = &quota.Credits{HasCredits: true, Balance: &balance}
			}
			if err := db.SaveQuotaEstimate(t.Context(), previous); err != nil {
				t.Fatal(err)
			}
			s := &Server{store: db}
			got := s.buildQuotaWindowCostForReport(t.Context(), 1, window, report, asOf, asOf)
			if got.EstimatedTotalUSD != nil || got.EstimatedRemainingUSD != nil || got.EstimateSource == "history" || got.UnavailableReason == "" {
				t.Fatalf("unusable historical estimate was carried: %+v", got)
			}
		})
	}
}

func seedSameCycleExhaustion(t *testing.T, db *store.Store, seconds int64, used float64) (quota.Window, *store.QuotaEstimate, int64) {
	t.Helper()
	const start int64 = 1_800_000_000_000
	window := quota.Window{LimitID: "codex", Role: "primary", WindowSeconds: seconds, ResetAt: start + seconds*1000, UsedPercent: 25}
	seedQuotaReading(t, db, 1, start-1, window)
	seedAccountCost(t, db, accountCostSeed{accountID: 1, start: start, completed: start + 1, cost: ptr(1000000), outcome: "succeeded", sent: "sent"})
	window.UsedPercent = 100
	seedQuotaReading(t, db, 1, start+1000, window)
	seedAccountCost(t, db, accountCostSeed{accountID: 1, start: start + 1200, completed: start + 1201, cost: ptr(1000000), outcome: "succeeded", sent: "sent"})
	asOf := start + 500
	if used == 100 {
		asOf = start + 1000
	}
	previous := &store.QuotaEstimate{AccountID: 1, LimitID: window.LimitID, Role: window.Role, StartAt: start, ResetAt: window.ResetAt,
		AsOf: asOf, UsedPercent: used, TotalUSD: 100 / used, BaseTotalUSD: 50 / used}
	return window, previous, start + 2000
}

func seedExhaustedDelta(t *testing.T, db *store.Store, readings, unknown int) (quota.Window, int64) {
	t.Helper()
	const start int64 = 1_800_000_000_000
	const hour = int64(time.Hour / time.Millisecond)
	// Logging began after the weekly cycle had already started. Only the
	// changes between retained quota readings can identify its full value.
	seedAccountCost(t, db, accountCostSeed{accountID: 2, start: start - 1, completed: start, cost: ptr(10), outcome: "succeeded", sent: "sent"})
	window := quota.Window{LimitID: "codex", Role: "secondary", WindowSeconds: 604800, ResetAt: start + 6*24*hour}
	for i := 0; i < readings; i++ {
		at := start + int64(i)*hour
		window.UsedPercent = 20 + 80*float64(i)/float64(readings-1)
		seedQuotaReading(t, db, 1, at, window)
		if i < readings-1 {
			cost := ptr(2_000_000)
			if i == unknown {
				cost = nil
			}
			seedAccountCost(t, db, accountCostSeed{accountID: 1, start: at + hour/2, completed: at + hour/2 + 1, cost: cost, outcome: "succeeded", sent: "sent"})
		}
	}
	return window, start + int64(readings)*hour
}

func quotaExhaustedQueryContext(t *testing.T, s *Server, cached bool) context.Context {
	t.Helper()
	if !cached {
		return t.Context()
	}
	usage, err := s.store.LoadAccountUsageSnapshot(t.Context(), 1, 0, newQuotaRecordPricer(s.quotaPriceSnapshot()))
	if err != nil {
		t.Fatal(err)
	}
	return context.WithValue(t.Context(), quotaQueryContextKey{}, &quotaQueryData{usage: usage,
		readings: map[quotaReadingKey]quotaReadingsResult{}, estimates: map[quotaHistoryKey]quotaEstimateResult{}})
}
