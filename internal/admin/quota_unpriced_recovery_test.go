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

func TestAccountsWeeklyEstimateUsesIndependentPricedIntervals(t *testing.T) {
	for _, test := range []struct {
		name, outcome                                                                        string
		evidence, snapshotBoundary, latePriced, missingPrice, contradictsSpend, wantEstimate bool
	}{
		{name: "success-missing-tokens", outcome: "succeeded", evidence: true, wantEstimate: true},
		{name: "success-model-missing-price", outcome: "succeeded", evidence: true, missingPrice: true, wantEstimate: true},
		{name: "clean-success-fit-contradicts-known-spend", outcome: "succeeded", evidence: true, contradictsSpend: true},
		{name: "failure-missing-tokens-at-snapshot", outcome: "cancelled", evidence: true, snapshotBoundary: true, wantEstimate: true},
		{name: "same-spend-without-independent-evidence", outcome: "succeeded"},
		{name: "priced-calls-settle-after-readings", outcome: "succeeded", evidence: true, latePriced: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := accountsLatencyStore(t, false)
			const stride int64 = 6 * 60_000
			asOf := time.Now().Add(-time.Second).UnixMilli()
			start := asOf - 25*stride
			window := quota.Window{LimitID: "codex", Role: quota.RoleSecondary, Kind: quota.KindWeekly,
				UsedPercent: 24, ResetAt: start + 604800000, WindowSeconds: 604800}
			f := &accountsLatencyFixture{store: db, asOf: asOf, windows: []quota.Window{window}}
			a := seedAccountsLatencyAccount(t, f, 0)
			ctx := t.Context()
			// The local history covers the whole cycle.
			seedAccountCost(t, db, accountCostSeed{accountID: a.ID, start: start - 2, completed: start - 1,
				cost: ptr(10), outcome: "succeeded", sent: "sent"})
			const known int64 = 504_521_030
			for i := int64(0); i <= 24; i++ {
				at := start + (i+1)*stride
				if test.evidence && i < 24 {
					point := window
					point.UsedPercent = float64(i)
					seedQuotaReading(t, db, a.ID, at, point)
					if i == 12 {
						// A repeated snapshot is still one historical observation.
						seedQuotaReading(t, db, a.ID, at, point)
					}
				}
				if i == 0 {
					continue
				}
				amount := int64(21_000_000)
				if test.contradictsSpend {
					amount = 18_000_000
				}
				if i == 24 {
					amount = known - 23*amount
				}
				requestStart := at - stride/2
				completed := requestStart + 1
				if test.latePriced && i < 24 || test.snapshotBoundary && i == 23 {
					completed = at + 1
				}
				seedAccountCost(t, db, accountCostSeed{accountID: a.ID, start: requestStart,
					completed: completed, cost: &amount, outcome: "succeeded", sent: "sent"})
			}
			unknown := store.UsageRecord{AccountID: a.ID, Model: "gpt-6-sol", StartedAt: asOf - stride/4,
				UpstreamSendState: "sent", RequestKind: "generation"}
			if test.missingPrice {
				unknown.Model = "unpriced-quota-fixture-model"
				unknown.InputTokens, unknown.OutputTokens = ptr(20), ptr(30)
			}
			id, err := db.StartUsageRecord(ctx, &unknown)
			if err != nil {
				t.Fatal(err)
			}
			unknown.Outcome, unknown.CompletedAt, unknown.StatusCode = test.outcome, asOf-1, 200
			if test.outcome == "cancelled" {
				unknown.StatusCode = 499
			}
			if test.snapshotBoundary {
				unknown.CompletedAt = asOf
			}
			if err := db.FinishUsageRecord(ctx, id, &unknown); err != nil {
				t.Fatal(err)
			}
			// A request beginning at the snapshot and a request completing
			// after it do not belong to the reported current spend.
			for _, timing := range [][2]int64{{asOf, asOf}, {asOf - 1, asOf + 1}} {
				seedAccountCost(t, db, accountCostSeed{accountID: a.ID, start: timing[0], completed: timing[1],
					cost: ptr(1_000_000_000), outcome: "succeeded", sent: "sent"})
			}
			s := New(Options{Store: db, Accounts: accounts.New(db, nil, nil, accounts.Options{})})
			for range 2 {
				response := accountsLatencyRequest(ctx, s).response
				var body struct{ Accounts []accountView }
				if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != 200 ||
					len(body.Accounts) != 1 || len(body.Accounts[0].Quota.WindowCosts) != 1 {
					t.Fatalf("accounts endpoint %d: %s (%v)", response.Code, response.Body, err)
				}
				got := body.Accounts[0].Quota.WindowCosts[0]
				if got.Usage == nil || got.Usage.PricedRequests != 24 || got.Usage.UnpricedRequests != 1 ||
					got.Usage.CostMicros != known || got.AsOf != asOf {
					t.Fatalf("wrong snapshot ledger: %+v (usage %+v)", got, got.Usage)
				}
				if test.wantEstimate {
					// 21 USD per percentage point from independent clean
					// movement, not the observed 504.52103 / current 24%.
					if got.EstimatedTotalUSD == nil || math.Abs(*got.EstimatedTotalUSD-2100) > 1e-9 ||
						got.EstimatedRemainingUSD == nil || math.Abs(*got.EstimatedRemainingUSD-1596) > 1e-9 ||
						got.EstimateMethod != "clean_delta" || got.EstimateMinimum != nil || got.UnavailableReason != "" {
						t.Fatalf("no trustworthy recovered estimate: %+v", got)
					}
				} else {
					assertObservedQuotaRatio(t, got, known, 24)
				}
			}
			saved, err := db.GetQuotaEstimate(ctx, a.ID, window.LimitID, window.Role)
			if err != nil || saved != nil {
				t.Fatalf("recovery must not persist an independent historical anchor: %+v (%v)", saved, err)
			}
		})
	}
}

// Compare the public estimate and provenance, not only whether a number exists.
func assertObservedQuotaRatio(t *testing.T, got quotaWindowCost, known int64, used float64) {
	t.Helper()
	recorded := float64(known) / 1e6
	whole := recorded / (used / 100)
	if got.EstimatedTotalUSD == nil || math.Abs(*got.EstimatedTotalUSD-whole) > 1e-9 ||
		got.EstimatedRemainingUSD == nil || math.Abs(*got.EstimatedRemainingUSD-(whole-recorded)) > 1e-9 ||
		got.EstimateMethod != "observed_ratio" || got.EstimateSource != "current" || got.EstimateMinimum != nil ||
		got.UnavailableReason != "" || got.PreviousAt != 0 || !got.Partial {
		t.Fatalf("expected rough snapshot ratio %.8f: %+v", whole, got)
	}
}
