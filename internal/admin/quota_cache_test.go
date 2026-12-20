package admin

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pi-gateway/internal/pricing"
	"pi-gateway/internal/store"
)

func newQuotaCacheFixture(t *testing.T) (*accountsLatencyFixture, *atomic.Int64) {
	t.Helper()
	f := newAccountsLatencyFixture(t, newAdminTestStore(t), 2)
	var pins atomic.Int64
	f.store.SetUsagePricing(func(ctx context.Context) (store.UsagePriceFunc, error) {
		pins.Add(1)
		return f.server.pricing.UsagePricing(ctx)
	})
	return f, &pins
}

func requireQuotaCachePins(t *testing.T, pins *atomic.Int64, want int64) {
	t.Helper()
	if got := pins.Load(); got != want {
		t.Fatalf("ledger scans=%d, want %d", got, want)
	}
}

func TestQuotaViewCacheInvalidatesOnlyTheAccountThatReceivedUsage(t *testing.T) {
	f, pins := newQuotaCacheFixture(t)
	a, b := f.accounts[0], f.accounts[1]
	if !quotaViewComplete(f.server.buildQuotaView(t.Context(), a)) ||
		!quotaViewComplete(f.server.buildQuotaView(t.Context(), b)) {
		t.Fatal("initial account views were incomplete")
	}
	requireQuotaCachePins(t, pins, 2)

	seedAccountCost(t, f.store, accountCostSeed{accountID: a.ID, start: f.now + 10, completed: f.now + 20,
		outcome: "cancelled", sent: "sent", cost: ptr(1000000)})
	updated := f.server.buildQuotaView(t.Context(), a)
	if updated.Cost == nil || updated.Cost.CostMicros == 0 {
		t.Fatal("the changed account did not observe its new usage")
	}
	requireQuotaCachePins(t, pins, 3)

	// A settlement for A must not evict B's independently valid quota view.
	if !quotaViewComplete(f.server.buildQuotaView(t.Context(), b)) {
		t.Fatal("unrelated account view became incomplete")
	}
	requireQuotaCachePins(t, pins, 3)
}

func TestQuotaViewCacheHistoryCleanupInvalidatesUnchangedAccounts(t *testing.T) {
	f, pins := newQuotaCacheFixture(t)
	a, b := f.accounts[0], f.accounts[1]
	f.server.buildQuotaView(t.Context(), a)
	f.server.buildQuotaView(t.Context(), b)
	requireQuotaCachePins(t, pins, 2)

	// These accounts were seeded directly in SQL, so neither has a local
	// settlement revision. Bulk cleanup must still invalidate both views.
	n, err := f.store.DeleteUsageRecordsBefore(t.Context(), f.now, 100, 1)
	if err != nil || n == 0 {
		t.Fatalf("history cleanup: %d, %v", n, err)
	}
	for _, account := range []*store.Account{a, b} {
		got := f.server.buildQuotaView(t.Context(), account)
		if got.Cost == nil || got.Cost.CostMicros != 0 {
			t.Fatalf("history cleanup left stale cost for account %d: %+v", account.ID, got.Cost)
		}
	}
	requireQuotaCachePins(t, pins, 4)
}

func TestQuotaViewCacheEarlierSettlementChangesSharedCoverage(t *testing.T) {
	f, pins := newQuotaCacheFixture(t)
	a, b := f.accounts[0], f.accounts[1]
	if _, err := f.store.ExecContext(t.Context(), "DELETE FROM usage_records WHERE request_id='coverage'"); err != nil {
		t.Fatal(err)
	}
	before := f.server.buildQuotaView(t.Context(), b)
	if len(before.WindowCosts) != 2 || before.WindowCosts[1].EstimateMethod != "observed_ratio" {
		t.Fatalf("weekly window should use its observed data without full coverage: %+v", before.WindowCosts)
	}
	known := before.WindowCosts[1].Usage.CostMicros
	requireQuotaCachePins(t, pins, 1)

	// Another account's earlier settled request makes the retained ledger
	// reach the weekly boundary. It must invalidate B's window estimate.
	start := f.now - int64(25*time.Hour/time.Millisecond)
	seedAccountCost(t, f.store, accountCostSeed{accountID: a.ID, start: start, completed: start + 1,
		outcome: "succeeded", sent: "sent", cost: ptr(1000000)})
	after := f.server.buildQuotaView(t.Context(), b)
	if len(after.WindowCosts) != 2 || after.WindowCosts[1].EstimatedTotalUSD == nil ||
		after.WindowCosts[1].Partial || after.WindowCosts[1].Usage.CostMicros != known {
		t.Fatalf("new global coverage did not recalibrate independently of other account spend: %+v", after.WindowCosts)
	}
	requireQuotaCachePins(t, pins, 2)
	f.server.buildQuotaView(t.Context(), b)
	requireQuotaCachePins(t, pins, 2)
}

func TestQuotaViewCacheSharesViewsWithoutFreezingAccountState(t *testing.T) {
	f, pins := newQuotaCacheFixture(t)
	a := f.accounts[0]
	first := f.server.viewAccount(t.Context(), a)
	second := f.server.viewAccount(t.Context(), a)
	if !reflect.DeepEqual(first.Quota, second.Quota) {
		t.Fatal("hot cache changed quota values")
	}
	requireQuotaCachePins(t, pins, 1)
	first.Quota.Cost.CostMicros = -1
	first.Quota.WindowCosts[0].Usage.CostMicros = -1
	*first.Quota.WindowCosts[0].EstimatedTotalUSD = -1
	first.Quota.Report.Windows[0].UsedPercent = -1
	a.Name, a.Enabled = "renamed", false
	third := f.server.viewAccount(t.Context(), a)
	if third.Name != "renamed" || third.Enabled || !reflect.DeepEqual(second.Quota, third.Quota) {
		t.Fatal("cached quota leaked mutable state or froze live account metadata")
	}
	requireQuotaCachePins(t, pins, 1)

	seedAccountCost(t, f.store, accountCostSeed{accountID: a.ID, start: f.now + 10, completed: f.now + 20,
		outcome: "cancelled", sent: "sent", cost: ptr(1000000)})
	settled := f.server.buildQuotaView(t.Context(), a)
	if settled.Cost.CostMicros <= second.Quota.Cost.CostMicros {
		t.Fatal("new settlement remained cached")
	}
	if !reflect.DeepEqual(settled.WindowCosts, second.Quota.WindowCosts) {
		t.Fatal("post-snapshot settlement entered old quota windows")
	}
	requireQuotaCachePins(t, pins, 2)

	settings, err := f.store.LoadSettings(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	settings.PricingOverridesJSON = `{"gpt-6.1-sol":2}`
	if err := f.store.SaveSettings(t.Context(), settings); err != nil {
		t.Fatal(err)
	}
	repriced := f.server.buildQuotaView(t.Context(), a)
	if repriced.Cost.CostMicros <= settled.Cost.CostMicros {
		t.Fatal("pricing settings did not invalidate the cache")
	}
	if !reflect.DeepEqual(repriced.WindowCosts, settled.WindowCosts) {
		t.Fatal("manual multiplier changed subscription quota")
	}
	requireQuotaCachePins(t, pins, 3)
}

func TestQuotaViewCacheInvalidatesCatalogReportIdentityAndRemoteWrites(t *testing.T) {
	f, pins := newQuotaCacheFixture(t)
	a := f.accounts[0]
	before := f.server.buildQuotaView(t.Context(), a)
	rates := &pricing.DecimalRates{Input: "1", CachedInput: "0.5", CacheWrite: "2", Output: "3"}
	manual := pricing.ModelPrice{Model: "gpt-6.1-sol", Standard: rates, Fast: rates, ContextMode: "same"}
	if _, err := f.server.pricing.SaveManual(t.Context(), f.server.pricing.Revision(), manual, "test"); err != nil {
		t.Fatal(err)
	}
	changed := f.server.buildQuotaView(t.Context(), a)
	if changed.Cost.CostMicros == before.Cost.CostMicros {
		t.Fatal("catalog change remained cached")
	}
	if !reflect.DeepEqual(changed.WindowCosts, before.WindowCosts) {
		t.Fatal("manual catalog changed quota list prices")
	}
	requireQuotaCachePins(t, pins, 2)

	snapshot := f.server.accounts.QuotaSnapshot(a)
	snapshot.Report.Windows[0].UsedPercent = 50
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	a.QuotaJSON = string(raw)
	updated := f.server.buildQuotaView(t.Context(), a)
	if *updated.WindowCosts[0].EstimatedTotalUSD != *changed.WindowCosts[0].EstimatedTotalUSD/2 {
		t.Fatal("new report remained cached")
	}
	requireQuotaCachePins(t, pins, 3)
	a.CodexRefreshToken = ""
	unlinked := f.server.buildQuotaView(t.Context(), a)
	if unlinked.Report != nil || len(unlinked.WindowCosts) != 0 || unlinked.Cost == nil {
		t.Fatal("unlink retained quota or lost ledger")
	}
	requireQuotaCachePins(t, pins, 4)

	// A write through another process does not advance this Store's local epoch.
	if _, err := f.store.ExecContext(t.Context(), `UPDATE usage_records SET output_tokens=output_tokens+100 WHERE account_id=?`, a.ID); err != nil {
		t.Fatal(err)
	}
	f.server.quotaViews.mu.Lock()
	f.server.quotaViews.entries[a.ID].expires = time.Now().Add(-time.Second)
	f.server.quotaViews.mu.Unlock()
	remote := f.server.buildQuotaView(t.Context(), a)
	if remote.Cost.CostMicros <= unlinked.Cost.CostMicros {
		t.Fatal("TTL did not pick up remote settlement")
	}
	requireQuotaCachePins(t, pins, 5)
}

func TestQuotaViewCacheCoalescesReadersAndDoesNotCacheErrors(t *testing.T) {
	f, _ := newQuotaCacheFixture(t)
	var pins atomic.Int64
	entered, release := make(chan struct{}), make(chan struct{})
	f.store.SetUsagePricing(func(ctx context.Context) (store.UsagePriceFunc, error) {
		if pins.Add(1) == 1 {
			close(entered)
			<-release
		}
		return f.server.pricing.UsagePricing(ctx)
	})
	const readers = 16
	results := make(chan quotaView, readers)
	var group sync.WaitGroup
	for range readers {
		group.Go(func() { results <- f.server.buildQuotaView(t.Context(), f.accounts[0]) })
	}
	<-entered
	close(release)
	group.Wait()
	close(results)
	for result := range results {
		if !quotaViewComplete(result) {
			t.Fatal("coalesced reader lost data")
		}
	}
	requireQuotaCachePins(t, &pins, 1)

	var attempts atomic.Int64
	f.store.SetUsagePricing(func(ctx context.Context) (store.UsagePriceFunc, error) {
		if attempts.Add(1) == 1 {
			return nil, errors.New("fixture pricing failure")
		}
		return f.server.pricing.UsagePricing(ctx)
	})
	if failed := f.server.buildQuotaView(t.Context(), f.accounts[0]); failed.Cost != nil {
		t.Fatal("failed query became measured zero")
	}
	if retry := f.server.buildQuotaView(t.Context(), f.accounts[0]); !quotaViewComplete(retry) {
		t.Fatal("query failure poisoned cache")
	}
	requireQuotaCachePins(t, &attempts, 2)
}

func TestQuotaViewCacheCancelledLeaderDoesNotPoisonWaiters(t *testing.T) {
	f, _ := newQuotaCacheFixture(t)
	var pins atomic.Int64
	entered := make(chan struct{})
	f.store.SetUsagePricing(func(ctx context.Context) (store.UsagePriceFunc, error) {
		if pins.Add(1) == 1 {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return f.server.pricing.UsagePricing(ctx)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	leader, follower := make(chan quotaView, 1), make(chan quotaView, 1)
	go func() { leader <- f.server.buildQuotaView(ctx, f.accounts[0]) }()
	<-entered
	go func() { follower <- f.server.buildQuotaView(t.Context(), f.accounts[0]) }()
	cancel()
	if result := <-leader; result.Cost != nil {
		t.Fatal("cancelled calculation was shown as complete")
	}
	if result := <-follower; !quotaViewComplete(result) {
		t.Fatal("waiter inherited cancelled leader")
	}
	requireQuotaCachePins(t, &pins, 2)
	if result := f.server.buildQuotaView(t.Context(), f.accounts[0]); !quotaViewComplete(result) {
		t.Fatal("successful retry not cached")
	}
	requireQuotaCachePins(t, &pins, 2)
}

func TestQuotaViewCacheBoundsCompletedAndPendingEntries(t *testing.T) {
	var cache quotaViewCache
	now := time.Now()
	view := quotaView{Cost: &store.UsageCost{CostMicros: 1}}
	for id := int64(1); id <= quotaViewCacheLimit+5; id++ {
		lease := cache.claim(id, quotaViewCacheKey{}, now)
		cache.finish(id, lease.entry, view, true, true, now)
	}
	if len(cache.entries) != quotaViewCacheLimit {
		t.Fatalf("cache size=%d", len(cache.entries))
	}
	clear(cache.entries)
	for id := int64(1); id <= quotaViewCacheLimit; id++ {
		cache.claim(id, quotaViewCacheKey{}, now)
	}
	if lease := cache.claim(quotaViewCacheLimit+1, quotaViewCacheKey{}, now); lease.entry != nil || len(cache.entries) != quotaViewCacheLimit {
		t.Fatal("pending entries exceeded memory bound")
	}
	for id, entry := range cache.entries {
		cache.finish(id, entry, quotaView{}, false, false, now)
	}
}
