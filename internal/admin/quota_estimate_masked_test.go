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

func TestAccountsWeeklyEstimateAcrossCancelledUsage(t *testing.T) {
	for _, mode := range []string{"clean-on-both-sides", "guarded-movement-insufficient", "multiple-unpriced-spans", "late-same-interval-sent", "no-zero-charge-assumption", "known-spend-exceeds-fit", "paid-balance-no-minimum"} {
		t.Run(mode, func(t *testing.T) {
			db := accountsLatencyStore(t, false)
			f := &accountsLatencyFixture{store: db, asOf: time.Now().Add(-time.Second).UnixMilli()}
			start := f.asOf - 180*60_000
			w := quota.Window{LimitID: "codex", Role: quota.RoleSecondary, Kind: quota.KindWeekly, UsedPercent: 11,
				ResetAt: start + 604800000, WindowSeconds: 604800}
			f.windows = []quota.Window{w}
			a := seedAccountsLatencyAccount(t, f, 0)
			seedAccountCost(t, db, accountCostSeed{accountID: a.ID, start: start - 1, completed: start, cost: ptr(10), outcome: "succeeded", sent: "sent"})
			pcts := []float64{0, 1, 2, 3, 3, 3, 4, 5, 6, 7, 8, 9, 10, 11, 11}
			v, ctx := w, t.Context()
			const step int64 = 360_000
			want := true
			wantUnknown := int64(1)
			var known int64
			for i, pct := range pcts {
				at := start + int64(i+1)*step
				v.UsedPercent = pct
				// Keep flat samples far enough apart to survive the production
				// deduplication rule, without exposing a real account timeline.
				seedQuotaReading(t, db, a.ID, at, v)
				trailingSpend := i == len(pcts)-1 && (mode == "known-spend-exceeds-fit" || mode == "paid-balance-no-minimum")
				if i > 0 && (pct > pcts[i-1] || trailingSpend) {
					amount := int64(10_000_000)
					if trailingSpend {
						amount = 25_000_000
					}
					if i == 6 && mode == "no-zero-charge-assumption" {
						amount += 5_000_000
					}
					seedAccountCost(t, db, accountCostSeed{accountID: a.ID, start: at - step/2, completed: at - step/2 + 1,
						cost: &amount, outcome: "succeeded", sent: "sent"})
					known += amount
				}
				if i != 4 && !(i == 7 && mode == "multiple-unpriced-spans") {
					continue
				}
				if i == 7 {
					want, wantUnknown = false, 2
				}
				r := store.UsageRecord{AccountID: a.ID, Model: "gpt-6-sol", StartedAt: at - step/2, UpstreamSendState: "sent"}
				id, err := db.StartUsageRecord(ctx, &r)
				if err != nil {
					t.Fatal(err)
				}
				r.Outcome, r.CompletedAt, r.StatusCode = "cancelled", r.StartedAt+500, 499
				if mode == "guarded-movement-insufficient" {
					r.CompletedAt, want = at+4*step, false
				}
				if mode == "late-same-interval-sent" {
					r.CompletedAt = at + step
				}
				if err := db.FinishUsageRecord(ctx, id, &r); err != nil {
					t.Fatal(err)
				}
			}
			s := New(Options{Store: db, Accounts: accounts.New(db, nil, nil, accounts.Options{})})
			if mode == "paid-balance-no-minimum" {
				balance := "1"
				report := &quota.Report{Credits: &quota.Credits{HasCredits: true, Balance: &balance}, Windows: f.windows}
				result := s.buildQuotaWindowCostForReport(ctx, a.ID, w, report, f.asOf, f.asOf)
				if result.EstimatedTotalUSD != nil || result.EstimateMinimum != nil || result.UnavailableReason != "credits" {
					t.Fatalf("paid usage leaked into estimate: %+v", result)
				}
				return
			}
			res := accountsLatencyRequest(ctx, s).response
			var body struct{ Accounts []accountView }
			if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil || res.Code != 200 || len(body.Accounts) != 1 || len(body.Accounts[0].Quota.WindowCosts) != 1 {
				t.Fatalf("account endpoint %d: %s (%v)", res.Code, res.Body, err)
			}
			got := body.Accounts[0].Quota.WindowCosts[0]
			if got.Usage == nil || got.Usage.UnpricedRequests != wantUnknown || got.Usage.CostMicros != known {
				t.Fatalf("ledger changed: %+v", got.Usage)
			}
			if mode == "known-spend-exceeds-fit" {
				wantMinimum := float64(known) / 1e6 / 0.12
				if got.EstimatedTotalUSD != nil || got.EstimatedRemainingUSD != nil || got.EstimateMinimum == nil || got.UnavailableReason != "unpriced" ||
					math.Abs(got.EstimateMinimum.TotalUSD-wantMinimum) > 1e-9 ||
					math.Abs(got.EstimateMinimum.RemainingUSD-(wantMinimum-float64(known)/1e6)) > 1e-9 {
					t.Fatalf("expected a distinct minimum, not a point estimate: %+v", got)
				}
			} else if !want {
				if got.EstimatedTotalUSD != nil || got.UnavailableReason != "unpriced" {
					t.Fatalf("unsafe fit: %+v", got)
				}
				return
			}
			if mode != "known-spend-exceeds-fit" && (got.EstimateMinimum != nil || got.EstimateMethod != "clean_delta" || got.EstimatedTotalUSD == nil || math.Abs(*got.EstimatedTotalUSD-1000) > 1e-9 ||
				got.EstimatedRemainingUSD == nil || math.Abs(*got.EstimatedRemainingUSD-890) > 1e-9) {
				t.Fatalf("clean spans did not recover estimate: %+v", got)
			}
			if saved, err := db.GetQuotaEstimate(ctx, a.ID, w.LimitID, w.Role); err != nil || saved != nil {
				t.Fatalf("contaminated cycle persisted as fresh evidence: %+v %v", saved, err)
			}
		})
	}
}
