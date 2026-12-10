package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"
)

// Exercise the reported deployment shape: an exhausted enabled account and an
// expired account which the operator has disabled. Keep a known pre-exhaustion
// reading so the fixture can distinguish complete subscription spend from a
// first-ever reading which already reports 100%.
func newLargeAccountsLatencyFixture(tb testing.TB, rows int) *accountsLatencyFixture {
	tb.Helper()
	f := newAccountsLatencyFixture(tb, accountsLatencyStore(tb, false), rows)
	for _, window := range f.windows {
		raw, err := json.Marshal(quota.Snapshot{Report: &quota.Report{
			FetchedAt: f.now - 3_600_001,
			Windows:   []quota.Window{window},
		}})
		if err != nil {
			tb.Fatal(err)
		}
		if err := f.store.RecordQuotaSnapshotJSON(tb.Context(), f.accounts[0].ID, string(raw)); err != nil {
			tb.Fatal(err)
		}
	}
	for i, account := range f.accounts {
		snapshot := f.server.accounts.QuotaSnapshot(account)
		for j := range snapshot.Report.Windows {
			snapshot.Report.Windows[j].UsedPercent = 100
			if i == 1 {
				snapshot.Report.Windows[j].ResetAt = f.now - 1000
			}
		}
		if i == 1 {
			snapshot.Report.FetchedAt = f.now - 2000
			account.ExpiresAt = f.now - 60_000
			account.Status = store.AccountStatusExpired
		}
		raw, err := json.Marshal(snapshot)
		if err != nil {
			tb.Fatal(err)
		}
		account.QuotaJSON = string(raw)
		account.QuotaUpdatedAt = snapshot.Report.FetchedAt
		_, err = f.store.ExecContext(tb.Context(), `UPDATE accounts SET
			quota_json=?,quota_updated_at=?,expires_at=?,status=? WHERE id=?`,
			account.QuotaJSON, account.QuotaUpdatedAt, account.ExpiresAt, account.Status, account.ID)
		if err != nil {
			tb.Fatal(err)
		}
	}
	return f
}

func TestAccountsListExhaustedAndDisabledAccounts(t *testing.T) {
	f := newLargeAccountsLatencyFixture(t, 10)
	result := accountsLatencyRequest(t.Context(), f.server)
	if result.response.Code != http.StatusOK {
		t.Fatalf("accounts response status=%d", result.response.Code)
	}
	var body struct {
		Accounts []accountView `json:"accounts"`
	}
	if err := json.Unmarshal(result.response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Accounts) != 2 {
		t.Fatalf("accounts=%d, want 2", len(body.Accounts))
	}
	for _, account := range body.Accounts {
		assertLargeAccountsLatencyAccount(t, account, f.accounts[1].ID)
	}
}

func assertLargeAccountsLatencyAccount(t *testing.T, account accountView, disabledID int64) {
	t.Helper()
	if account.Quota.Cost == nil || account.Quota.Cost.CostMicros <= 0 {
		t.Fatalf("account %d lost retained spend", account.ID)
	}
	if account.ID == disabledID {
		if account.Enabled || account.TokenExpiresInMS >= 0 {
			t.Fatal("disabled expired account state changed")
		}
		return
	}
	assertExhaustedAccountCapacity(t, account)
}

func assertExhaustedAccountCapacity(t *testing.T, account accountView) {
	t.Helper()
	if len(account.Quota.WindowCosts) != 2 {
		t.Fatalf("exhausted account windows=%d, want 2", len(account.Quota.WindowCosts))
	}
	for _, cost := range account.Quota.WindowCosts {
		if cost.Usage == nil || cost.EstimatedTotalUSD == nil || cost.EstimatedRemainingUSD == nil {
			t.Fatalf("known exhaustion lost estimate: %+v", cost)
		}
		if *cost.EstimatedTotalUSD != float64(cost.Usage.CostMicros)/1e6 || *cost.EstimatedRemainingUSD != 0 {
			t.Fatalf("known 100%% capacity differs from fully recorded spend: %+v", cost)
		}
	}
}

// Use -benchtime=1x to compare first-load latency. Subsequent scenarios first
// warm the endpoint, then invalidate only the view, advance the quota report,
// or settle one request. All seed/mutation work is excluded from timing.
//
//	PI_GATEWAY_TEST_POSTGRES_DSN=... go test ./internal/admin -run '^$' \
//	  -bench '^BenchmarkAccountsListLargeHistory$' -benchtime=1x -count=1
func BenchmarkAccountsListLargeHistory(b *testing.B) {
	for _, scenario := range []string{"first_load", "hot", "view_expired", "quota_refresh", "one_settlement"} {
		b.Run(scenario, func(b *testing.B) {
			f := newLargeAccountsLatencyFixture(b, 100_000)
			if scenario != "first_load" {
				benchmarkAccountsEndpointRequest(b, f)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				prepareLargeAccountsLatencyIteration(b, f, scenario, i)
				b.StartTimer()
				benchmarkAccountsEndpointRequest(b, f)
			}
		})
	}
}

func prepareLargeAccountsLatencyIteration(b *testing.B, f *accountsLatencyFixture, scenario string, iteration int) {
	b.Helper()
	switch scenario {
	case "view_expired":
		f.server.quotaViews.mu.Lock()
		for _, entry := range f.server.quotaViews.entries {
			entry.expires = time.Now().Add(-time.Second)
		}
		f.server.quotaViews.mu.Unlock()
	case "quota_refresh":
		a := f.accounts[0]
		snapshot := f.server.accounts.QuotaSnapshot(a)
		snapshot.Report.FetchedAt++
		raw, err := json.Marshal(snapshot)
		if err != nil {
			b.Fatal(err)
		}
		a.QuotaJSON = string(raw)
		if _, err := f.store.ExecContext(b.Context(), `UPDATE accounts SET quota_json=? WHERE id=?`, a.QuotaJSON, a.ID); err != nil {
			b.Fatal(err)
		}
	case "one_settlement":
		r := &store.UsageRecord{AccountID: f.accounts[0].ID, Model: "gpt-6.1-sol",
			RequestID: fmt.Sprintf("incremental-%d", iteration), StartedAt: f.now + int64(iteration),
			InputTokens: ptr(10000), CachedTokens: ptr(8000), OutputTokens: ptr(1000)}
		id, err := f.store.StartUsageRecord(b.Context(), r)
		if err != nil {
			b.Fatal(err)
		}
		r.Outcome, r.UpstreamSendState = "succeeded", "sent"
		r.StatusCode, r.CompletedAt = http.StatusOK, r.StartedAt+1
		if err := f.store.FinishUsageRecord(b.Context(), id, r); err != nil {
			b.Fatal(err)
		}
	}
}

// Include settlement's transactional bookkeeping in the measurement. The
// parallel case targets one account to expose contention on a revision row.
func BenchmarkAccountsSettlementWrites(b *testing.B) {
	for _, parallel := range []bool{false, true} {
		b.Run(fmt.Sprintf("parallel=%t", parallel), func(b *testing.B) {
			benchmarkAccountSettlementWrites(b, parallel)
		})
	}
}

func benchmarkAccountSettlementWrites(b *testing.B, parallel bool) {
	f := newAccountsLatencyFixture(b, accountsLatencyStore(b, false), 10)
	var sequence atomic.Int64
	write := func() { writeAccountSettlement(b, f, sequence.Add(1)) }
	b.ReportAllocs()
	b.ResetTimer()
	if parallel {
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				write()
			}
		})
	} else {
		for i := 0; i < b.N; i++ {
			write()
		}
	}
}

func writeAccountSettlement(b *testing.B, f *accountsLatencyFixture, n int64) {
	r := &store.UsageRecord{AccountID: f.accounts[0].ID, Model: "gpt-6.1-sol",
		RequestID: fmt.Sprintf("write-overhead-%d", n), StartedAt: f.now + n,
		InputTokens: ptr(10000), CachedTokens: ptr(8000), OutputTokens: ptr(1000)}
	id, err := f.store.StartUsageRecord(b.Context(), r)
	if err != nil {
		b.Error(err)
		return
	}
	r.Outcome, r.UpstreamSendState = "succeeded", "sent"
	r.StatusCode, r.CompletedAt = http.StatusOK, r.StartedAt+1
	if err := f.store.FinishUsageRecord(b.Context(), id, r); err != nil {
		b.Error(err)
	}
}
