package admin

import (
	"encoding/json"
	"math"
	"testing"

	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"
)

func seedQuotaReading(t *testing.T, db *store.Store, accountID, at int64, windows ...quota.Window) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"report": quota.Report{FetchedAt: at, Windows: windows}})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.RecordQuotaSnapshotJSON(t.Context(), accountID, string(data)); err != nil {
		t.Fatal(err)
	}
}

func seedQuotaCall(t *testing.T, db *store.Store, record store.UsageRecord) int64 {
	t.Helper()
	outcome := record.Outcome
	id, err := db.StartUsageRecord(t.Context(), &record)
	if err != nil {
		t.Fatal(err)
	}
	record.Outcome = outcome
	if err := db.FinishUsageRecord(t.Context(), id, &record); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestQuotaCostUsesSubscriptionPriceAndWireTier(t *testing.T) {
	const start int64 = 1_800_000_000_000
	for _, tc := range []struct {
		name, served, details string
		want                  int64
	}{
		{"missing tier uses sent Fast", "", "", 32250},
		{"confirmed Fast", "priority", "", 32250},
		{"legacy default is confirmed", "default", "", 12900},
		{"API default is confirmed", "default", `{"upstream_host":"api.openai.com","sent_tier":"priority","served_tier":"default"}`, 12900},
		{"Codex generic default uses sent Fast", "default", `{"upstream_host":"chatgpt.com","sent_tier":"priority","served_tier":"default"}`, 32250},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newAdminTestStore(t)
			id := seedQuotaCall(t, db, store.UsageRecord{AccountID: 1, Model: "gpt-6.1-sol", StartedAt: start, CompletedAt: start + 1,
				Outcome: "succeeded", UpstreamSendState: "sent", RequestedServiceTier: "priority", ServiceTier: tc.served, BillingDetails: tc.details,
				InputTokens: ptr(10000), CachedTokens: ptr(9000), CacheWriteTokens: ptr(0), OutputTokens: ptr(1000), CostMicros: ptr(777)})
			s := &Server{store: db}
			got := s.buildQuotaWindowCost(t.Context(), 1, quota.Window{LimitID: "codex", Role: "primary", UsedPercent: 25,
				ResetAt: start + 18000000, WindowSeconds: 18000}, start+1000, start+1000)
			if got.UnavailableReason != "" || got.Usage == nil || got.Usage.CostMicros != tc.want || got.EstimatedTotalUSD == nil ||
				*got.EstimatedTotalUSD != float64(tc.want)/1e6*4 || got.EstimateSource != "current" || got.EstimatedBaseTotalUSD != nil {
				t.Fatalf("quota cost = %+v; usage = %+v", got, got.Usage)
			}
			var settled int64
			if err := db.QueryRowContext(t.Context(), `SELECT cost_micros FROM usage_records WHERE id=?`, id).Scan(&settled); err != nil || settled != 777 {
				t.Fatalf("settled bill changed: %d, %v", settled, err)
			}
		})
	}
}

func TestQuotaCostReturnsBaseWithoutLongContextPremium(t *testing.T) {
	const start int64 = 1_800_000_000_000
	db := newAdminTestStore(t)
	seedQuotaCall(t, db, store.UsageRecord{AccountID: 1, Model: "gpt-6.1-sol", StartedAt: start, CompletedAt: start + 1,
		Outcome: "succeeded", UpstreamSendState: "sent", RequestedServiceTier: "priority",
		InputTokens: ptr(300000), CachedTokens: ptr(200000), CacheWriteTokens: ptr(0), OutputTokens: ptr(1000)})
	s := &Server{store: db}
	got := s.buildQuotaWindowCost(t.Context(), 1, quota.Window{LimitID: "codex", Role: "primary", UsedPercent: 25,
		ResetAt: start + 18000000, WindowSeconds: 18000}, start+1000, start+1000)
	if got.Usage == nil || got.Usage.CostMicros != 1137500 || got.EstimatedTotalUSD == nil || *got.EstimatedTotalUSD != 4.55 ||
		got.EstimatedBaseTotalUSD == nil || *got.EstimatedBaseTotalUSD != 2.3 || got.EstimatedBaseRemainingUSD == nil || math.Abs(*got.EstimatedBaseRemainingUSD-1.725) > 1e-9 {
		t.Fatalf("context estimate = %+v; usage = %+v", got, got.Usage)
	}
}

func TestQuotaCostPricesLegacyUsageWithoutCacheBreakdown(t *testing.T) {
	const start int64 = 1_800_000_000_000
	db := newAdminTestStore(t)
	seedQuotaCall(t, db, store.UsageRecord{AccountID: 1, Model: "gpt-6-sol", StartedAt: start, CompletedAt: start + 1,
		Outcome: "succeeded", UpstreamSendState: "sent", InputTokens: ptr(0), OutputTokens: ptr(100000)})
	s := &Server{store: db}
	got := s.buildQuotaWindowCost(t.Context(), 1, quota.Window{LimitID: "codex", Role: "primary", UsedPercent: 25,
		ResetAt: start + 18000000, WindowSeconds: 18000}, start+1000, start+1000)
	if got.UnavailableReason != "" || got.Usage == nil || got.Usage.CostMicros != 1000000 || got.EstimatedTotalUSD == nil || *got.EstimatedTotalUSD != 4 {
		t.Fatalf("legacy cache breakdown prevented projection: %+v; usage = %+v", got, got.Usage)
	}
}

func TestQuotaCostUsesCoverageToChooseEstimateMethod(t *testing.T) {
	const start int64 = 1_800_000_000_000
	db := newAdminTestStore(t)
	s := &Server{store: db}
	window := quota.Window{LimitID: "codex", Role: "primary", UsedPercent: 25, ResetAt: start + 18000000, WindowSeconds: 18000}
	seedAccountCost(t, db, accountCostSeed{accountID: 1, start: start + 100, completed: start + 101, cost: ptr(1000000), outcome: "succeeded", sent: "sent"})
	got := s.buildQuotaWindowCost(t.Context(), 1, window, start+1000, start+1000)
	assertObservedQuotaRatio(t, got, 1_000_000, 25)
	if previous, err := db.GetQuotaEstimate(t.Context(), 1, window.LimitID, window.Role); err != nil || previous != nil {
		t.Fatalf("partial window became a historical anchor: %+v (%v)", previous, err)
	}
	// It is the gateway's log lifetime, not this account's first call, that
	// establishes whether the entire window could have been observed.
	seedAccountCost(t, db, accountCostSeed{accountID: 2, start: start - 1, completed: start, cost: ptr(10), outcome: "succeeded", sent: "sent"})
	got = s.buildQuotaWindowCost(t.Context(), 1, window, start+1000, start+1000)
	if got.UnavailableReason != "" || got.EstimatedTotalUSD == nil || *got.EstimatedTotalUSD != 4 {
		t.Fatalf("another account's earlier history did not establish coverage: %+v", got)
	}
}

func TestQuotaCostCarriesOnlyAcrossReset(t *testing.T) {
	const start int64 = 1_800_000_000_000
	db := newAdminTestStore(t)
	seedAccountCost(t, db, accountCostSeed{accountID: 1, start: start, completed: start + 1, cost: ptr(10000000), outcome: "succeeded", sent: "sent"})
	s := &Server{store: db}
	window := quota.Window{LimitID: "codex", Role: "primary", UsedPercent: 25, ResetAt: start + 18000000, WindowSeconds: 18000}
	first := s.buildQuotaWindowCost(t.Context(), 1, window, start+1000, start+1000)
	if first.EstimatedTotalUSD == nil || *first.EstimatedTotalUSD != 40 {
		t.Fatalf("first cycle = %+v", first)
	}
	window.UsedPercent = 2
	same := s.buildQuotaWindowCost(t.Context(), 1, window, start+2000, start+2000)
	assertObservedQuotaRatio(t, same, 10_000_000, 2)
	window.ResetAt += 18000000
	// A new server uses the persisted estimate, with its origin visible.
	s = &Server{store: db}
	carried := s.buildQuotaWindowCost(t.Context(), 1, window, start+18001000, start+18001000)
	if carried.EstimatedTotalUSD == nil || *carried.EstimatedTotalUSD != 40 || carried.EstimatedRemainingUSD == nil || *carried.EstimatedRemainingUSD != 39.2 ||
		carried.EstimateSource != "history" || carried.PreviousAt != first.AsOf || carried.UnavailableReason != "" {
		t.Fatalf("next cycle did not carry its estimate: %+v", carried)
	}
	window.UsedPercent = 25
	seedAccountCost(t, db, accountCostSeed{accountID: 1, start: start + 18001001, completed: start + 18001002, cost: ptr(20000000), outcome: "succeeded", sent: "sent"})
	current := s.buildQuotaWindowCost(t.Context(), 1, window, start+18002000, start+18002000)
	if current.EstimatedTotalUSD == nil || *current.EstimatedTotalUSD != 80 || current.EstimateSource != "current" || current.PreviousAt != 0 {
		t.Fatalf("new data did not replace carried estimate: %+v", current)
	}
}

func TestQuotaCostCreditsAndExhaustedCalls(t *testing.T) {
	const start int64 = 1_800_000_000_000
	db := newAdminTestStore(t)
	seedAccountCost(t, db, accountCostSeed{accountID: 1, start: start, completed: start + 1, cost: ptr(1000000), outcome: "succeeded", sent: "sent"})
	s := &Server{store: db}
	window := quota.Window{LimitID: "codex", Role: "primary", UsedPercent: 25, ResetAt: start + 18000000, WindowSeconds: 18000}
	positive := "12"
	seedQuotaReading(t, db, 1, start-1, window)
	report := &quota.Report{Windows: []quota.Window{window}, Credits: &quota.Credits{HasCredits: true, Balance: &positive}}
	paid := s.buildQuotaWindowCostForReport(t.Context(), 1, window, report, start+1000, start+1000)
	if paid.UnavailableReason != "credits" || paid.EstimatedTotalUSD != nil {
		t.Fatalf("separate paid balance was treated as included usage: %+v", paid)
	}
	window.UsedPercent = 100
	dry := s.buildQuotaWindowCost(t.Context(), 1, window, start+1000, start+1000)
	if dry.EstimatedTotalUSD == nil || dry.EstimatedRemainingUSD == nil || *dry.EstimatedRemainingUSD != 0 {
		t.Fatalf("first exhausted reading = %+v", dry)
	}
	seedAccountCost(t, db, accountCostSeed{accountID: 1, start: start + 1100, completed: start + 1101, cost: ptr(1000000), outcome: "succeeded", sent: "sent"})
	mixed := s.buildQuotaWindowCost(t.Context(), 1, window, start+2000, start+2000)
	if mixed.UnavailableReason != "" || mixed.EstimatedTotalUSD == nil || *mixed.EstimatedTotalUSD != *dry.EstimatedTotalUSD ||
		mixed.EstimatedRemainingUSD == nil || *mixed.EstimatedRemainingUSD != 0 || mixed.EstimateSource != "history" ||
		mixed.PreviousAt != dry.AsOf || mixed.Usage == nil || mixed.Usage.CostMicros != 2000000 {
		t.Fatalf("calls after exhaustion changed the known window value or hid recorded usage: %+v", mixed)
	}
	short := quota.Window{LimitID: "codex", Role: "secondary", UsedPercent: 25, ResetAt: start + 18000000, WindowSeconds: 18000}
	report = &quota.Report{Windows: []quota.Window{window, short}}
	mixed = s.buildQuotaWindowCostForReport(t.Context(), 1, short, report, start+2000, start+2000)
	if mixed.UnavailableReason != "credits" || mixed.EstimatedTotalUSD != nil {
		t.Fatalf("other exhausted window did not disqualify shared calls: %+v", mixed)
	}
}
