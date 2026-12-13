package admin

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync"
	"time"

	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"
)

const quotaViewCacheTTL = 5 * time.Second
const quotaViewCacheLimit = 512

type quotaViewCacheKey struct {
	account                              [32]byte
	accountUsageRevision, usageViewEpoch uint64
	quotaCoverageRevision                uint64
	prices, quotaPrices                  [32]byte
	available                            bool
}

type quotaViewCacheEntry struct {
	key     quotaViewCacheKey
	view    quotaView
	expires time.Time
	started time.Time
	done    chan struct{}
	shared  bool
}

// Only small completed views survive a request. Pending work is coalesced per
// account, and neither a mutex nor an SQL connection is held by its waiters.
type quotaViewCache struct {
	mu      sync.Mutex
	entries map[int64]*quotaViewCacheEntry
}

type quotaViewCacheLease struct {
	entry *quotaViewCacheEntry
	wait  <-chan struct{}
	view  quotaView
	hit   bool
}

func (s *Server) quotaViewKey(account *store.Account) quotaViewCacheKey {
	h := sha256.New()
	for _, value := range []string{account.QuotaJSON, account.QuotaError, account.CodexRefreshToken, account.CodexAccountID} {
		fmt.Fprintf(h, "%d:%s", len(value), value)
	}
	fmt.Fprintf(h, ":%d", account.QuotaUpdatedAt)
	key := quotaViewCacheKey{
		accountUsageRevision: s.store.AccountUsageRevision(account.ID),
		usageViewEpoch:       s.store.UsageViewEpoch(),
		quotaPrices:          s.quotaPriceSnapshot().ValuationKey(),
		available:            s.accounts.QuotaClient() != nil,
	}
	if account.CodexLinked() {
		key.quotaCoverageRevision = s.store.QuotaCoverageRevision()
	}
	copy(key.account[:], h.Sum(nil))
	if s.pricing != nil {
		key.prices = s.pricing.Snapshot().ValuationKey()
	}
	return key
}

func (s *Server) cachedQuotaView(ctx context.Context, account *store.Account) quotaView {
	for {
		if ctx.Err() != nil {
			return s.calculateQuotaView(ctx, account)
		}
		key := s.quotaViewKey(account)
		lease := s.quotaViews.claim(account.ID, key, time.Now())
		if lease.hit {
			return cloneQuotaView(lease.view)
		}
		if lease.wait != nil {
			if view, ok := waitQuotaView(ctx, lease, key); ok {
				return view
			}
			continue
		}
		queryCtx, data := s.prepareQuotaQuery(ctx, account)
		view := s.calculateQuotaView(queryCtx, account)
		shared := ctx.Err() == nil && data.err == nil && quotaViewComplete(view)
		// A settlement or price update during the calculation must not publish
		// the old generation as a current cache entry.
		cacheable := shared && !data.saveSkipped && key == s.quotaViewKey(account)
		s.quotaViews.finish(account.ID, lease.entry, view, shared, cacheable, time.Now())
		return cloneQuotaView(view)
	}
}

func waitQuotaView(ctx context.Context, lease quotaViewCacheLease, key quotaViewCacheKey) (quotaView, bool) {
	select {
	case <-ctx.Done():
		return quotaView{}, false
	case <-lease.wait:
		// Existing readers may share a successful in-flight snapshot even
		// when a settlement prevents keeping it for future requests.
		if lease.entry.shared && lease.entry.key == key && time.Now().Before(lease.entry.expires) {
			return cloneQuotaView(lease.entry.view), true
		}
		return quotaView{}, false
	}
}

func (c *quotaViewCache) claim(id int64, key quotaViewCacheKey, now time.Time) quotaViewCacheLease {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[int64]*quotaViewCacheEntry{}
	}
	if entry := c.entries[id]; entry != nil {
		if entry.done != nil {
			return quotaViewCacheLease{entry: entry, wait: entry.done}
		}
		if entry.key == key && now.Before(entry.expires) {
			return quotaViewCacheLease{view: entry.view, hit: true}
		}
		delete(c.entries, id)
	}
	if len(c.entries) >= quotaViewCacheLimit && !c.evictCompleted() {
		return quotaViewCacheLease{}
	}
	entry := &quotaViewCacheEntry{key: key, started: now, done: make(chan struct{})}
	c.entries[id] = entry
	return quotaViewCacheLease{entry: entry}
}

func (c *quotaViewCache) evictCompleted() bool {
	var selected int64
	var expires time.Time
	for id, entry := range c.entries {
		if entry.done == nil && (expires.IsZero() || entry.expires.Before(expires)) {
			selected, expires = id, entry.expires
		}
	}
	if expires.IsZero() {
		return false
	}
	delete(c.entries, selected)
	return true
}

func (c *quotaViewCache) finish(id int64, entry *quotaViewCacheEntry, view quotaView, shared, cacheable bool, now time.Time) {
	if entry == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry.view = view
	entry.shared = shared
	entry.expires = now.Add(quotaViewCacheTTL)
	for _, window := range view.Windows {
		reset := time.UnixMilli(window.ResetAt)
		if reset.After(entry.started) && reset.Before(entry.expires) {
			entry.expires = reset
		}
	}
	if !cacheable {
		delete(c.entries, id)
	}
	close(entry.done)
	entry.done = nil
}

func quotaViewComplete(view quotaView) bool {
	if view.Cost == nil {
		return false
	}
	for _, cost := range view.WindowCosts {
		if cost.UnavailableReason == "query_failed" {
			return false
		}
	}
	return true
}

// No response may mutate the cached aggregate or provider snapshot used by
// another request. The history rows and credentials are never retained here.
func cloneQuotaView(v quotaView) quotaView {
	v.Cost = cloneQuotaValue(v.Cost)
	v.Session, v.Weekly = cloneQuotaValue(v.Session), cloneQuotaValue(v.Weekly)
	v.Windows = append([]quota.Window{}, v.Windows...)
	v.WindowCosts = append([]quotaWindowCost{}, v.WindowCosts...)
	for i := range v.WindowCosts {
		c := &v.WindowCosts[i]
		c.Usage = cloneQuotaValue(c.Usage)
		c.EstimateMinimum = cloneQuotaValue(c.EstimateMinimum)
		c.EstimatedTotalUSD, c.EstimatedRemainingUSD = cloneQuotaValue(c.EstimatedTotalUSD), cloneQuotaValue(c.EstimatedRemainingUSD)
		c.EstimatedBaseTotalUSD, c.EstimatedBaseRemainingUSD = cloneQuotaValue(c.EstimatedBaseTotalUSD), cloneQuotaValue(c.EstimatedBaseRemainingUSD)
	}
	if v.Report != nil {
		v.Report = cloneQuotaValue(v.Report)
		v.Report.Windows = append([]quota.Window(nil), v.Report.Windows...)
		v.Report.Raw = append([]byte(nil), v.Report.Raw...)
		v.Report.Credits = cloneQuotaValue(v.Report.Credits)
		if v.Report.Credits != nil {
			v.Report.Credits.Balance = cloneQuotaValue(v.Report.Credits.Balance)
		}
		v.Report.SpendControl = cloneQuotaValue(v.Report.SpendControl)
	}
	if v.ResetCredits != nil {
		v.ResetCredits = cloneQuotaValue(v.ResetCredits)
		v.ResetCredits.Credits = append([]quota.ResetCredit(nil), v.ResetCredits.Credits...)
	}
	return v
}

func cloneQuotaValue[T any](value *T) *T {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}
