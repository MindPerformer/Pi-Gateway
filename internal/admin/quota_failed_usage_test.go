package admin

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"pi-gateway/internal/accounts"
	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"
)

func TestAccountsEstimateWithThreeFailedCalls(t *testing.T) {
	for _, mode := range []string{"short-prefix", "weekly-prefix", "saved-anchor", "weekly-tail", "weekly-tail-partial-history", "short-tail", "short-tail-partial-history", "no-evidence", "successful-unpriced", "late-anchor", "contradiction", "reset", "prepaid", "not-sent"} {
		t.Run(mode, func(t *testing.T) {
			db := accountsLatencyStore(t, false)
			f := &accountsLatencyFixture{store: db, asOf: time.Now().Add(-time.Second).UnixMilli()}
			start := f.asOf - 120_000
			seconds := int64(604800)
			if mode == "short-prefix" || mode == "short-tail" || mode == "short-tail-partial-history" {
				seconds = 18000
			}
			w := quota.Window{LimitID: "codex", Role: quota.RoleSecondary, UsedPercent: 11, ResetAt: start + seconds*1000, WindowSeconds: seconds}
			f.windows = []quota.Window{w}
			a := seedAccountsLatencyAccount(t, f, 0)
			ctx := t.Context()
			if mode != "weekly-tail-partial-history" && mode != "short-tail-partial-history" {
				seedAccountCost(t, db, accountCostSeed{accountID: a.ID, start: start - 1, completed: start, cost: ptr(10), outcome: "succeeded", sent: "sent"})
			}
			tailOnly := mode == "weekly-tail" || mode == "weekly-tail-partial-history" ||
				mode == "short-tail" || mode == "short-tail-partial-history"
			readAt := start + 20_000
			early := w
			early.UsedPercent = 6
			wantMethod, wantFailures, wantMicros := "clean_prefix", int64(3), int64(9_000_000)
			knownBefore := start + 200
			if mode == "late-anchor" {
				knownBefore = readAt + 1
			}
			outcome, sent := "failed", "sent"
			if mode == "successful-unpriced" {
				outcome = "succeeded"
			}
			if mode == "not-sent" {
				sent, wantFailures, wantMethod = "not_sent", 0, "current"
			}
			if !tailOnly {
				seedAccountCost(t, db, accountCostSeed{accountID: a.ID, start: start + 50, completed: knownBefore, cost: ptr(6_000_000), outcome: "succeeded", sent: "sent"})
				tailMicros := int64(3_000_000)
				if mode == "contradiction" {
					tailMicros, wantMethod, wantMicros = 10_000_000, "", 16_000_000
				}
				seedAccountCost(t, db, accountCostSeed{accountID: a.ID, start: start + 80_000, completed: start + 81_000, cost: &tailMicros, outcome: "succeeded", sent: "sent"})
			}
			for i := range int64(3) {
				status := 200
				if mode == "not-sent" {
					status = 502
				}
				at := start + 30_000 + i
				if tailOnly {
					at = start + 100 + i
				}
				r := store.UsageRecord{AccountID: a.ID, Model: "gpt-6-sol", StartedAt: at, UpstreamSendState: sent, RequestKind: "generation"}
				id, err := db.StartUsageRecord(ctx, &r)
				if err != nil {
					t.Fatal(err)
				}
				r.Outcome, r.CompletedAt, r.StatusCode = outcome, at+1, status
				if err := db.FinishUsageRecord(ctx, id, &r); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "saved-anchor":
				if err := db.SaveQuotaEstimate(ctx, &store.QuotaEstimate{AccountID: a.ID, LimitID: w.LimitID, Role: w.Role,
					StartAt: start, ResetAt: w.ResetAt, AsOf: readAt, UsedPercent: 6, TotalUSD: 100, BaseTotalUSD: 100}); err != nil {
					t.Fatal(err)
				}
			case "weekly-tail", "weekly-tail-partial-history", "short-tail", "short-tail-partial-history":
				// Independent clean samples after the failed requests. Their fixed
				// amount and quota progress imply $100, not an estimate that treats failures as free.
				wantMethod, wantMicros = "clean_delta", 10_500_000
				if mode == "weekly-tail-partial-history" || mode == "short-tail-partial-history" {
					// The log begins inside the cycle and includes a reading before
					// the failures. The generic delta would consume an unknown span.
					seedAccountCost(t, db, accountCostSeed{accountID: a.ID, start: start + 10, completed: start + 20, cost: ptr(0), outcome: "succeeded", sent: "sent"})
					preFailure := w
					preFailure.UsedPercent = 0
					seedQuotaReading(t, db, a.ID, start+50, preFailure)
				}
				for i := range int64(5) {
					p := w
					p.UsedPercent = 0.5 + 2.625*float64(i)
					at := start + 20_000 + i*20_000
					seedQuotaReading(t, db, a.ID, at, p)
					if i < 4 {
						seedAccountCost(t, db, accountCostSeed{accountID: a.ID, start: at + 1000, completed: at + 1100, cost: ptr(2_625_000), outcome: "succeeded", sent: "sent"})
					}
				}
			case "no-evidence":
				wantMethod = ""
			default:
				seedQuotaReading(t, db, a.ID, readAt, early)
			}
			if mode == "reset" || mode == "prepaid" {
				wantMethod = ""
				if mode == "reset" {
					dip := w
					dip.UsedPercent = 4 // even a small retreat invalidates the earlier anchor
					seedQuotaReading(t, db, a.ID, start+50_000, dip)
				} else {
					balance := "1"
					raw, err := json.Marshal(quota.Snapshot{Report: &quota.Report{FetchedAt: f.asOf, Windows: f.windows, Credits: &quota.Credits{HasCredits: true, Balance: &balance}}})
					if err != nil {
						t.Fatal(err)
					}
					if _, err := db.ExecContext(ctx, "UPDATE accounts SET quota_json=? WHERE id=?", string(raw), a.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
			if mode == "successful-unpriced" || mode == "late-anchor" {
				wantMethod = ""
			}
			s := New(Options{Store: db, Accounts: accounts.New(db, nil, nil, accounts.Options{})})
			res := accountsLatencyRequest(ctx, s).response
			var response struct {
				Accounts []accountView `json:"accounts"`
			}
			if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil || res.Code != 200 || len(response.Accounts) != 1 || len(response.Accounts[0].Quota.WindowCosts) != 1 {
				t.Fatalf("account endpoint: %d %s (%v)", res.Code, res.Body, err)
			}
			got := response.Accounts[0].Quota.WindowCosts[0]
			if got.Usage == nil || got.Usage.UnpricedRequests != wantFailures || got.Usage.CostMicros != wantMicros {
				t.Fatalf("usage changed: %+v expected $%f and %d unpriced", got.Usage, float64(wantMicros)/1e6, wantFailures)
			}
			if wantMethod == "" {
				if mode == "prepaid" {
					if got.EstimatedTotalUSD != nil || got.UnavailableReason != "credits" {
						t.Fatalf("mixed paid spend estimated the subscription: %+v", got)
					}
				} else {
					assertObservedQuotaRatio(t, got, wantMicros, w.UsedPercent)
				}
				return
			}
			want := 100.0
			if wantMethod == "current" {
				want = 900.0 / 11
				if got.EstimateSource != "current" {
					t.Fatalf("expected current: %+v", got)
				}
			} else if got.EstimateMethod != wantMethod || got.PreviousAt == 0 {
				t.Fatalf("missing real anchor for %s: %+v", wantMethod, got)
			}
			if got.EstimatedTotalUSD == nil || math.Abs(*got.EstimatedTotalUSD-want) > 1e-9 ||
				got.EstimatedRemainingUSD == nil || math.Abs(*got.EstimatedRemainingUSD-want*.89) > 1e-9 {
				t.Fatalf("wrong cycle estimate: %+v", got)
			}
			if wantMethod != "current" {
				saved, err := db.GetQuotaEstimate(ctx, a.ID, w.LimitID, w.Role)
				if err != nil || saved != nil && saved.AsOf != readAt {
					t.Fatalf("recovered estimate became fresh evidence: %+v %v", saved, err)
				}
			}
		})
	}
}
