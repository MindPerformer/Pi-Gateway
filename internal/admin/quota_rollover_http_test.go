package admin

import (
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"pi-gateway/internal/accounts"
	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"
)

func TestAccountsWeeklyEstimateAfterIdleRollover(t *testing.T) {
	const hour = int64(time.Hour / time.Millisecond)
	const week = 168 * hour
	for _, tc := range []struct {
		name  string
		idle  int64
		saved bool
		mode  string
		want  bool
	}{
		{"contiguous saved", 0, true, "", true},
		{"idle saved", 8 * hour, true, "", true},
		{"idle reconstructed", 8 * hour, false, "", true},
		{"overlapping windows", -8 * hour, true, "", false},
		{"overlapping readings", -8 * hour, false, "", false},
		{"stale history", week + hour, true, "", false},
		{"stale readings", week + hour, false, "", false},
		{"complete prior bill without a saved estimate or delta series", 8 * hour, false, "complete", true},
		{"unpriced prior bill", 8 * hour, false, "unpriced", false},
		{"prior bill with prepaid credits", 8 * hour, false, "paid", false},
		{"sparse incomplete prior bill", 8 * hour, false, "partial", false},
		{"weekly duration as classified by quota parser", 8 * hour, false, "weekly-band", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := accountsLatencyStore(t, false)
			ctx := t.Context()
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			now := store.NowMS()
			currentStart, asOf := now-hour, now-1000
			previousReset := currentStart - tc.idle
			const token = "fixture-refresh"
			a := &store.Account{Name: "rollover", AccountID: "rollover", Enabled: true}
			if err := db.CreateAccount(ctx, a); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, "UPDATE accounts SET codex_refresh_token=?,codex_account_id=? WHERE id=?", token, "fixture-codex", a.ID); err != nil {
				t.Fatal(err)
			}
			w := quota.Window{LimitID: "codex", Role: quota.RoleSecondary, Kind: quota.KindWeekly, WindowSeconds: 604800, ResetAt: previousReset}
			if tc.mode == "weekly-band" {
				w.WindowSeconds += 60
			}
			duration := w.WindowSeconds * 1000
			start := previousReset - 24*hour
			coverage := start - 1
			if tc.mode == "complete" || tc.mode == "unpriced" || tc.mode == "paid" {
				coverage = previousReset - duration - 1
			}
			seedAccountCost(t, db, accountCostSeed{accountID: a.ID, start: coverage, completed: coverage + 1, cost: ptr(10), outcome: "succeeded", sent: "sent"})
			for i := 0; i < 5; i++ {
				at := start + int64(i)*hour
				w.UsedPercent = 20 + float64(i)*5
				if tc.mode == "paid" && i == 1 {
					balance := "2"
					raw, err := json.Marshal(quota.Snapshot{Report: &quota.Report{FetchedAt: at, Windows: []quota.Window{w}, Credits: &quota.Credits{HasCredits: true, Balance: &balance}}})
					if err != nil {
						t.Fatal(err)
					}
					if err := db.RecordQuotaSnapshotJSON(ctx, a.ID, string(raw)); err != nil {
						t.Fatal(err)
					}
				} else if tc.mode == "" || tc.mode == "weekly-band" || i == 4 {
					seedQuotaReading(t, db, a.ID, at, w)
				}
				if i < 4 {
					cost := ptr(1_000_000)
					if tc.mode == "unpriced" && i == 1 {
						cost = nil
					}
					if tc.mode == "complete" || tc.mode == "unpriced" || tc.mode == "paid" {
						if i == 0 {
							cost = ptr(5_000_000)
						}
					}
					seedAccountCost(t, db, accountCostSeed{accountID: a.ID, start: at + hour/2, completed: at + hour/2 + 1, cost: cost, outcome: "succeeded", sent: "sent"})
				}
			}
			if tc.saved {
				e := &store.QuotaEstimate{AccountID: a.ID, LimitID: w.LimitID, Role: w.Role, StartAt: w.ResetAt - week, ResetAt: w.ResetAt,
					AsOf: start + 4*hour, UsedPercent: 40, TotalUSD: 20, BaseTotalUSD: 20, ExpectedRefreshToken: token}
				if err := db.SaveQuotaEstimate(ctx, e); err != nil {
					t.Fatal(err)
				}
			}
			w.ResetAt, w.UsedPercent = currentStart+duration, 3
			raw, err := json.Marshal(quota.Snapshot{Report: &quota.Report{FetchedAt: asOf, Windows: []quota.Window{w}}})
			if err != nil {
				t.Fatal(err)
			}
			if err = db.SaveAccountQuotaIfCurrent(ctx, a.ID, token, string(raw), "", ""); err != nil {
				t.Fatal(err)
			}
			seedAccountCost(t, db, accountCostSeed{accountID: a.ID, start: asOf - 10, completed: asOf - 1, cost: ptr(1_000_000), outcome: "succeeded", sent: "sent"})
			s := New(Options{Store: db, Accounts: accounts.New(db, nil, nil, accounts.Options{Logger: logger}), Logger: logger})
			response := accountsLatencyRequest(ctx, s).response
			var body struct {
				Accounts []accountView `json:"accounts"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != 200 || len(body.Accounts) != 1 || len(body.Accounts[0].Quota.WindowCosts) != 1 {
				t.Fatalf("weekly quota missing from accounts: status %d: %v", response.Code, err)
			}
			got := body.Accounts[0].Quota.WindowCosts[0]
			if got.Usage == nil || got.Usage.CostMicros != 1_000_000 {
				t.Fatalf("historical estimate must not alter current-cycle spend: %+v", got)
			}
			if tc.want {
				if got.EstimatedTotalUSD == nil || *got.EstimatedTotalUSD != 20 || got.EstimateSource != "history" || got.PreviousAt != start+4*hour {
					t.Fatalf("expected archived $20 at 3%% after rollover: %+v", got)
				}
			} else if got.EstimatedTotalUSD != nil || got.UnavailableReason != "low_usage" {
				t.Fatalf("overlapping or stale history must not supply a total: %+v", got)
			}
		})
	}
}
