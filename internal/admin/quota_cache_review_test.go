package admin

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"
)

func TestQuotaViewCacheResetDuringCalculationDoesNotReturnOldCycle(t *testing.T) {
	for _, delay := range []time.Duration{0, time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			var cache quotaViewCache
			started := time.Unix(1_800_000_000, 0)
			reset := started.Add(time.Second)
			finished := reset.Add(delay)
			key := quotaViewCacheKey{}
			lease := cache.claim(1, key, started)
			view := quotaView{
				Cost:    &store.UsageCost{CostMicros: 100},
				Windows: []quota.Window{{LimitID: "codex", ResetAt: reset.UnixMilli()}},
			}
			cache.finish(1, lease.entry, view, true, true, finished)
			next := cache.claim(1, key, finished)
			if next.hit || next.wait != nil || next.entry == nil {
				t.Fatal("a reset during calculation kept the previous cycle cached")
			}
			cache.finish(1, next.entry, quotaView{}, false, false, finished)
		})
	}
}

func TestQuotaViewCacheAlreadyExpiredWindowStillUsesBoundedCache(t *testing.T) {
	var cache quotaViewCache
	started := time.Unix(1_800_000_000, 0)
	finished := started.Add(time.Millisecond)
	key := quotaViewCacheKey{}
	lease := cache.claim(1, key, started)
	view := quotaView{
		Cost:        &store.UsageCost{CostMicros: 100},
		Windows:     []quota.Window{{LimitID: "codex", ResetAt: started.Add(-time.Second).UnixMilli()}},
		WindowCosts: []quotaWindowCost{{LimitID: "codex", UnavailableReason: "expired"}},
	}
	cache.finish(1, lease.entry, view, true, true, finished)
	if hot := cache.claim(1, key, finished.Add(time.Second)); !hot.hit {
		t.Fatal("an already expired provider report forced another ledger scan")
	}
	atTTL := finished.Add(quotaViewCacheTTL)
	next := cache.claim(1, key, atTTL)
	if next.hit || next.wait != nil || next.entry == nil {
		t.Fatal("an expired provider report outlived the normal cache TTL")
	}
	cache.finish(1, next.entry, quotaView{}, false, false, atTTL)
}

func TestQuotaViewCacheSharedWaitersRespectIdentityAndExpiry(t *testing.T) {
	key := quotaViewCacheKey{}
	other := key
	other.account[0] = 1
	for _, tc := range []struct {
		name     string
		waitKey  quotaViewCacheKey
		finished time.Time
		want     bool
	}{
		{"same_generation", key, time.Now().Add(time.Hour), true},
		{"different_credential", other, time.Now().Add(time.Hour), false},
		{"expired_snapshot", key, time.Now().Add(-time.Hour), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cache quotaViewCache
			started := tc.finished.Add(-time.Second)
			leader := cache.claim(1, key, started)
			waiter := cache.claim(1, tc.waitKey, started)
			view := quotaView{Cost: &store.UsageCost{CostMicros: 100}}
			cache.finish(1, leader.entry, view, true, false, tc.finished)
			if _, shared := waitQuotaView(t.Context(), waiter, tc.waitKey); shared != tc.want {
				t.Fatalf("shared=%v, want %v", shared, tc.want)
			}
		})
	}
}

func TestQuotaViewCachePricingChangeDuringCalculationCannotPublishOldGeneration(t *testing.T) {
	f, _ := newQuotaCacheFixture(t)
	a := f.accounts[0]
	before := f.server.buildQuotaView(t.Context(), a)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pins, pinned, release := blockFirstQuotaReviewPrice(f)
	result := make(chan quotaView, 1)
	go func() { result <- f.server.buildQuotaView(ctx, a) }()
	awaitQuotaReviewSignal(t, ctx, pinned)
	waiterCtx := &quotaReviewWaitContext{Context: ctx, waiting: make(chan struct{})}
	follower := make(chan quotaView, 1)
	go func() { follower <- f.server.buildQuotaView(waiterCtx, a) }()
	awaitQuotaReviewSignal(t, ctx, waiterCtx.waiting)
	requireQuotaCachePins(t, pins, 1)
	settings, err := f.store.LoadSettings(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	settings.PricingOverridesJSON = `{"gpt-6.1-sol":2}`
	if err := f.store.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	close(release)
	old := awaitQuotaReviewView(t, ctx, result)
	if old.Cost == nil || old.Cost.CostMicros != before.Cost.CostMicros {
		t.Fatal("in-flight calculation did not retain its pinned prices")
	}
	if shared := awaitQuotaReviewView(t, ctx, follower); !reflect.DeepEqual(shared, old) {
		t.Fatal("a waiting request did not share the successful snapshot it joined")
	}
	requireQuotaCachePins(t, pins, 1)
	current := f.server.buildQuotaView(ctx, a)
	if current.Cost == nil || current.Cost.CostMicros != 2*old.Cost.CostMicros {
		t.Fatal("new request reused a calculation from the previous pricing generation")
	}
	requireQuotaCachePins(t, pins, 2)
	f.server.buildQuotaView(ctx, a)
	requireQuotaCachePins(t, pins, 2)
}

func blockFirstQuotaReviewPrice(f *accountsLatencyFixture) (*atomic.Int64, <-chan struct{}, chan struct{}) {
	pinned, release := make(chan struct{}), make(chan struct{})
	var pins atomic.Int64
	f.store.SetUsagePricing(func(ctx context.Context) (store.UsagePriceFunc, error) {
		attempt := pins.Add(1)
		price, err := f.server.pricing.UsagePricing(ctx)
		if err != nil {
			return nil, err
		}
		if attempt == 1 {
			close(pinned)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return price, nil
	})
	return &pins, pinned, release
}

// Done is first observed when cachedQuotaView joins the pending calculation.
// The scan counter independently rejects accidental duplicate leaders.
type quotaReviewWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *quotaReviewWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func awaitQuotaReviewSignal(t *testing.T, ctx context.Context, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatal("calculation did not reach the expected pricing or waiting boundary")
	}
}

func awaitQuotaReviewView(t *testing.T, ctx context.Context, values <-chan quotaView) quotaView {
	t.Helper()
	select {
	case value := <-values:
		return value
	case <-ctx.Done():
		t.Fatal("calculation did not finish after its prices changed")
		return quotaView{}
	}
}
