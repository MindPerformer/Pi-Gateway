package admin

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"pi-gateway/internal/modelpricing"
	"pi-gateway/internal/pricing"
	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"
)

func TestAccountsListIdleMetadataRefreshKeepsValuation(t *testing.T) {
	n := 500
	if os.Getenv("PI_GATEWAY_TEST_LARGE_ACCOUNT") == "1" {
		n = 50000
	}
	f := newAccountsLatencyFixture(t, accountsLatencyStore(t, false), n)
	prices := f.server.pricing
	valued := 0
	f.store.SetUsagePricing(func(ctx context.Context) (store.UsagePriceFunc, error) {
		fn, err := prices.UsagePricing(ctx)
		if err != nil {
			return nil, err
		}
		return func(r store.UsageRecord) store.UsageValuation { valued++; return fn(r) }, nil
	})
	first := accountsLatencyRequest(t.Context(), f.server)
	assertAccountsLatencyResult(t, first)
	oldRef := prices.Snapshot()
	for _, id := range []string{"first", "second"} {
		if _, err := prices.SaveSource(t.Context(), prices.Revision(), modelpricing.Source{ID: id, URL: "https://example.com", Format: "standard"}); err != nil {
			t.Fatal(err)
		}
	}
	if oldRef == prices.Snapshot() {
		t.Fatal("fixture must exercise a real new pricing revision")
	}
	valued = 0
	// Expire the outer HTTP memo explicitly; no wall-clock sleep required.
	f.server.quotaViews = quotaViewCache{}
	next := accountsLatencyRequest(t.Context(), f.server)
	assertAccountsLatencyResult(t, next)
	t.Logf("first accounts GET=%s, after idle+pricing metadata=%s, revalued=%d", first.elapsed, next.elapsed, valued)
	if valued != 0 {
		t.Fatalf("metadata-only revision should not revalue %d settled rows", valued)
	}
	if next.response.Body.String() != first.response.Body.String() {
		t.Fatal("metadata-only revision changed displayed values")
	}
	rates := &pricing.DecimalRates{Input: "99", CachedInput: "10", Output: "99"}
	if _, err := prices.SaveManual(t.Context(), prices.Revision(), pricing.ModelPrice{Model: "gpt-6.1-sol", Standard: rates, Fast: rates}, "test"); err != nil {
		t.Fatal(err)
	}
	valued = 0
	repriced := accountsLatencyRequest(t.Context(), f.server)
	assertAccountsLatencyResult(t, repriced)
	if valued == 0 || repriced.response.Body.String() == next.response.Body.String() {
		t.Fatal("a real price change did not refresh account valuations")
	}
}

func TestWeeklyPartialHistoryCarriesAtThreePercentWithoutExtrapolating(t *testing.T) {
	db := newAdminTestStore(t)
	ctx := t.Context()
	const start int64 = 1_800_000_000_000
	const hour = int64(time.Hour / time.Millisecond)
	const week = 168 * hour
	const reset = start + 144*hour
	const token = "test-binding"
	if err := db.CreateAccount(ctx, &store.Account{Name: "weekly-fixture", AccountID: "weekly-fixture", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE accounts SET codex_refresh_token=? WHERE id=1", token); err != nil {
		t.Fatal(err)
	}
	seedAccountCost(t, db, accountCostSeed{accountID: 2, start: start - 1, completed: start, cost: ptr(10), outcome: "succeeded", sent: "sent"})
	w := quota.Window{LimitID: "codex", Role: "secondary", Kind: quota.KindWeekly, WindowSeconds: 604800, ResetAt: reset}
	for i := 0; i < 5; i++ {
		w.UsedPercent = 20 + float64(i)*5
		at := start + int64(i)*hour
		raw, err := json.Marshal(quota.Snapshot{Report: &quota.Report{FetchedAt: at, Windows: []quota.Window{w}}})
		if err != nil {
			t.Fatal(err)
		}
		if err = db.RecordQuotaSnapshotJSON(ctx, 1, string(raw)); err != nil {
			t.Fatal(err)
		}
		if i < 4 {
			seedAccountCost(t, db, accountCostSeed{accountID: 1, start: at + hour/2, completed: at + hour/2 + 1, cost: ptr(1000000), outcome: "succeeded", sent: "sent"})
		}
	}
	s := &Server{store: db}
	fitted := s.buildQuotaWindowCostForReport(ctx, 1, w, nil, start+4*hour, start+4*hour, token)
	if fitted.EstimateMethod != "delta" || fitted.EstimatedTotalUSD == nil || *fitted.EstimatedTotalUSD != 20 {
		t.Fatalf("expected validated delta, got %+v", fitted)
	}
	w.ResetAt += week
	w.UsedPercent = 3
	const reading = reset + hour
	seedAccountCost(t, db, accountCostSeed{accountID: 1, start: reading - 10, completed: reading - 1, cost: ptr(1000000), outcome: "succeeded", sent: "sent"})
	for _, existing := range []bool{true, false} {
		if !existing {
			// An upgrade from the old implementation has readings, but no held estimate.
			if _, err := db.ExecContext(ctx, "DELETE FROM quota_estimates"); err != nil {
				t.Fatal(err)
			}
		}
		got := s.buildQuotaWindowCostForReport(ctx, 1, w, nil, reading, reading, token)
		if got.EstimateSource != "history" || got.EstimatedTotalUSD == nil || *got.EstimatedTotalUSD != 20 || got.Usage == nil || got.Usage.CostMicros != 1000000 {
			t.Fatalf("saved=%v: expected historical $20, separate $1 observed: %+v", existing, got)
		}
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM quota_readings"); err != nil {
		t.Fatal(err)
	}
	unsupported := s.buildQuotaWindowCostForReport(ctx, 1, w, nil, reading, reading, token)
	if unsupported.EstimatedTotalUSD != nil || unsupported.UnavailableReason != "low_usage" {
		t.Fatalf("a rounded 3%% without trustworthy evidence must not produce a total: %+v", unsupported)
	}

}

func TestPreviousWeeklyFitUsesPairedHistoricalBuckets(t *testing.T) {
	const minute = int64(time.Minute / time.Millisecond)
	const hour = 60 * minute
	const week = 168 * hour
	const reset = int64(1_800_000_000_000)
	const start = reset - 24*hour
	for _, tc := range []struct {
		name      string
		pct       float64
		omitToday bool
		want      bool
	}{
		{"deduplicated sibling", 55, false, true},
		{"dry sibling omitted today", 100, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := accountsLatencyStore(t, false)
			account := &store.Account{Name: "safe", AccountID: "safe", Enabled: true}
			if err := db.CreateAccount(t.Context(), account); err != nil {
				t.Fatal(err)
			}
			seedAccountCost(t, db, accountCostSeed{accountID: account.ID + 1, start: start - 1, completed: start, cost: ptr(10), outcome: "succeeded", sent: "sent"})
			weekly := quota.Window{LimitID: "codex", Role: quota.RoleSecondary, Kind: quota.KindWeekly, WindowSeconds: 604800, ResetAt: reset}
			short := quota.Window{LimitID: "codex", Role: quota.RolePrimary, Kind: quota.KindShortTerm, WindowSeconds: 18000, ResetAt: start + 3*hour, UsedPercent: tc.pct}
			for i := 0; i <= 6; i++ {
				at := start + int64(i)*minute
				weekly.UsedPercent = 20 + float64(5*i)
				raw, err := json.Marshal(quota.Snapshot{Report: &quota.Report{FetchedAt: at, Windows: []quota.Window{weekly, short}}})
				if err != nil {
					t.Fatal(err)
				}
				if err = db.RecordQuotaSnapshotJSON(t.Context(), account.ID, string(raw)); err != nil {
					t.Fatal(err)
				}
				if i < 6 {
					seedAccountCost(t, db, accountCostSeed{accountID: account.ID, start: at + minute/2, completed: at + minute/2 + 1, cost: ptr(1_000_000), outcome: "succeeded", sent: "sent"})
				}
			}
			sib, err := db.QuotaReadings(t.Context(), account.ID, "codex", quota.RolePrimary, start, start+6*minute)
			if err != nil || len(sib) != 2 || sib[1].At != start+5*minute {
				t.Fatalf("expected writer deduplication at minute 6: %+v (%v)", sib, err)
			}
			now := reset + hour
			weekly.ResetAt, weekly.UsedPercent = reset+week, 3
			short.ResetAt, short.UsedPercent = now+3*hour, 30
			current := &quota.Report{FetchedAt: now, Windows: []quota.Window{weekly}}
			if !tc.omitToday {
				current.Windows = append(current.Windows, short)
			}
			seedAccountCost(t, db, accountCostSeed{accountID: account.ID, start: now - 10, completed: now - 1, cost: ptr(1_000_000), outcome: "succeeded", sent: "sent"})
			s := &Server{store: db}
			cost := s.buildQuotaWindowCostForReport(t.Context(), account.ID, weekly, current, now, now)
			if cost.Usage == nil || cost.Usage.CostMicros != 1_000_000 {
				t.Fatalf("observed spend changed: %+v", cost)
			}
			if tc.want {
				if cost.EstimateSource != "history" || cost.EstimatedTotalUSD == nil || *cost.EstimatedTotalUSD != 20 || cost.PreviousAt != start+5*minute {
					t.Fatalf("expected earlier paired estimate of $20, got %+v", cost)
				}
			} else if cost.EstimatedTotalUSD != nil {
				t.Fatalf("historically dry sibling produced unsafe estimate: %+v", cost)
			}
		})
	}
}
