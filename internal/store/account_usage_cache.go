package store

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"sync"
)

// AccountUsageSnapshotKey identifies immutable pricing inputs. Both values must
// be comparable; callers normally pass their current pricing snapshot pointers.
// Local settings/provider changes and remote pricing overrides are also tracked
// by the store, independently of these catalog identities.
type AccountUsageSnapshotKey struct {
	Prices, QuotaPrices any
}

type accountSnapshotKey struct {
	AccountUsageSnapshotKey
	epoch            uint64
	settingsRevision int64
	hasQuota         bool
	hasPrice         bool
}

type accountUsageVersion struct{ revision, generation int64 }

// Only scalar contributions survive a query. Models, billing JSON, request
// bodies, credentials and the pricing closure are never retained here.
type accountUsageContribution struct {
	cost     UsageCost
	quota    QuotaUsageCall
	hasQuota bool
}

type accountSnapshotState struct {
	key     accountSnapshotKey
	version accountUsageVersion
	cost    UsageCost
	records map[int64]accountUsageContribution
	callIDs []int64
	calls   []QuotaUsageCall
}

const accountSnapshotCacheAccounts = 32
const accountSnapshotCacheRows = 524288

type accountSnapshotEntry struct {
	gate   chan struct{}
	state  *accountSnapshotState
	active int
	rows   int
	used   uint64
}

type accountUsageSnapshotCache struct {
	mu      sync.Mutex
	entries map[int64]*accountSnapshotEntry
	rows    int
	clock   uint64
}

func (c *accountUsageSnapshotCache) acquire(id int64) *accountSnapshotEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[int64]*accountSnapshotEntry)
	}
	entry := c.entries[id]
	if entry == nil {
		entry = &accountSnapshotEntry{gate: make(chan struct{}, 1)}
		if len(c.entries) < accountSnapshotCacheAccounts || c.evict() {
			c.entries[id] = entry
		}
	}
	c.clock++
	entry.used, entry.active = c.clock, entry.active+1
	return entry
}

func (c *accountUsageSnapshotCache) evict() bool {
	var id int64
	var oldest *accountSnapshotEntry
	for candidate, entry := range c.entries {
		if entry.active == 0 && (oldest == nil || entry.used < oldest.used) {
			id, oldest = candidate, entry
		}
	}
	if oldest == nil {
		return false
	}
	c.rows -= oldest.rows
	delete(c.entries, id)
	return true
}

func (c *accountUsageSnapshotCache) release(id int64, entry *accountSnapshotEntry, held bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry.active--
	if c.entries[id] != entry {
		return
	}
	if held {
		c.rows -= entry.rows
		entry.rows = 0
		if entry.state != nil {
			entry.rows = len(entry.state.records)
		}
		c.rows += entry.rows
	}
	for c.rows > accountSnapshotCacheRows && c.evict() {
	}
}

// LoadCachedAccountUsageSnapshot revalidates small durable revision rows on
// every call and prices only changed usage records. There is no periodic full
// ledger scan: unchanged, disabled and exhausted accounts reuse their compact
// contributions even when the outer HTTP view expires or its quota changes.
// The uncached LoadAccountUsageSnapshot remains the independent reference path.
func (s *Store) LoadCachedAccountUsageSnapshot(ctx context.Context, accountID, quotaSince int64,
	key AccountUsageSnapshotKey, quotaPrice func(UsageRecord) (int64, int64, bool),
	currentKey ...func() AccountUsageSnapshotKey) (*AccountUsageSnapshot, error) {
	if accountID <= 0 {
		return nil, errors.New("store: account usage snapshot requires an account")
	}
	cacheKey := accountSnapshotKey{AccountUsageSnapshotKey: key, epoch: s.UsageViewEpoch(), hasQuota: quotaPrice != nil}
	// Read the settings revision before pinning. A concurrent override update
	// cannot label old pinned prices with its newer revision, even across processes.
	settingsRevision, err := s.accountSnapshotSettingsRevision(ctx)
	if err != nil {
		return nil, err
	}
	cacheKey.settingsRevision = settingsRevision
	pinnedKeyMatches := s.accountSnapshotKeyCurrent(cacheKey, currentKey)
	price, err := s.currentUsagePricing(ctx)
	if err != nil {
		return nil, err
	}
	cacheKey.hasPrice = price != nil
	afterPinRevision, err := s.accountSnapshotSettingsRevision(ctx)
	if err != nil {
		return nil, err
	}
	pinnedKeyMatches = pinnedKeyMatches && settingsRevision == afterPinRevision && s.accountSnapshotKeyCurrent(cacheKey, currentKey)
	entry := s.accountSnapshots.acquire(accountID)
	select {
	case entry.gate <- struct{}{}:
		defer func() {
			s.accountSnapshots.release(accountID, entry, true)
			<-entry.gate
		}()
	case <-ctx.Done():
		s.accountSnapshots.release(accountID, entry, false)
		return nil, ctx.Err()
	}
	previous := entry.state
	if !pinnedKeyMatches {
		// Never apply a newly pinned price to old-valued contributions. A price
		// change during pinning gets one complete calculation at the pinned
		// prices, without publishing it under a mismatched cache identity.
		previous = nil
	}
	data, err := s.loadAccountSnapshotChanges(ctx, accountID, cacheKey, previous, price, quotaPrice)
	if err != nil {
		return nil, err
	}
	state := applyAccountSnapshotChanges(entry.state, cacheKey, data)
	if pinnedKeyMatches && s.accountSnapshotKeyCurrent(cacheKey, currentKey) {
		entry.state = state
	}
	return state.snapshot(quotaSince, data.firstOwnAt), nil
}

func (s *Store) accountSnapshotSettingsRevision(ctx context.Context) (int64, error) {
	var revision int64
	err := s.QueryRowContext(ctx, `SELECT settings_revision FROM usage_cache_metadata WHERE singleton=1`).Scan(&revision)
	return revision, err
}

func (s *Store) accountSnapshotKeyCurrent(key accountSnapshotKey, current []func() AccountUsageSnapshotKey) bool {
	if key.epoch != s.UsageViewEpoch() {
		return false
	}
	for _, get := range current {
		if get() != key.AccountUsageSnapshotKey {
			return false
		}
	}
	return true
}

type accountSnapshotChanges struct {
	version    accountUsageVersion
	full       bool
	firstOwnAt int64
	records    map[int64]accountUsageContribution
}

func (s *Store) loadAccountSnapshotChanges(ctx context.Context, accountID int64, key accountSnapshotKey,
	previous *accountSnapshotState, price UsagePriceFunc, quotaPrice func(UsageRecord) (int64, int64, bool)) (*accountSnapshotChanges, error) {
	coverageRevision := s.QuotaCoverageRevision()
	data, err := withStoreTransaction(s, ctx, &sql.TxOptions{ReadOnly: true}, func(tx *storeTx) (*accountSnapshotChanges, error) {
		out := &accountSnapshotChanges{}
		if err := tx.QueryRowContext(ctx, `SELECT coalesce((SELECT revision FROM account_usage_versions WHERE account_id=?),0),
 coalesce((SELECT generation FROM account_usage_versions WHERE account_id=?),0)`, accountID, accountID).
			Scan(&out.version.revision, &out.version.generation); err != nil {
			return nil, err
		}
		if quotaPrice != nil {
			if err := tx.QueryRowContext(ctx, `SELECT coalesce(min(started_at),0) FROM usage_records WHERE outcome<>'running'`).Scan(&out.firstOwnAt); err != nil {
				return nil, err
			}
		}
		out.full = previous == nil || previous.key != key || previous.version.generation != out.version.generation
		if out.full || previous.version.revision != out.version.revision {
			if err := tx.readAccountSnapshotChanges(ctx, accountID, previous, out, price, quotaPrice); err != nil {
				return nil, err
			}
		}
		return out, tx.Commit()
	})
	if err == nil && quotaPrice != nil {
		s.observeUsageCoverage(data.firstOwnAt, coverageRevision)
	}
	return data, err
}

const accountSnapshotColumns = `u.id,u.api_key_id,u.account_id,u.model,u.requested_service_tier,u.service_tier,u.billing_details,
 u.outcome,u.status_code,u.upstream_send_state,u.input_tokens,u.cached_tokens,u.cache_write_tokens,u.output_tokens,
 u.cost_micros,u.started_at,u.completed_at,p.cost_micros`

func (tx *storeTx) readAccountSnapshotChanges(ctx context.Context, accountID int64, previous *accountSnapshotState,
	out *accountSnapshotChanges, price UsagePriceFunc, quotaPrice func(UsageRecord) (int64, int64, bool)) error {
	query := `SELECT ` + accountSnapshotColumns + ` FROM usage_records u LEFT JOIN usage_repriced_costs p ON p.usage_record_id=u.id
 WHERE u.account_id=? AND u.outcome<>'running'`
	args := []any{accountID}
	if !out.full {
		query = `SELECT ` + accountSnapshotColumns + ` FROM account_usage_changes c JOIN usage_records u ON u.id=c.usage_record_id
 LEFT JOIN usage_repriced_costs p ON p.usage_record_id=u.id WHERE c.account_id=? AND c.revision>?`
		args = append(args, previous.version.revision)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	out.records = make(map[int64]accountUsageContribution)
	for rows.Next() {
		var r UsageRecord
		var repriced *int64
		if err := rows.Scan(&r.ID, &r.APIKeyID, &r.AccountID, &r.Model, &r.RequestedServiceTier, &r.ServiceTier, &r.BillingDetails,
			&r.Outcome, &r.StatusCode, &r.UpstreamSendState, &r.InputTokens, &r.CachedTokens, &r.CacheWriteTokens, &r.OutputTokens,
			&r.CostMicros, &r.StartedAt, &r.CompletedAt, &repriced); err != nil {
			return err
		}
		out.records[r.ID] = accountRecordContribution(r, repriced, price, quotaPrice)
	}
	return rows.Err()
}

func accountRecordContribution(r UsageRecord, repriced *int64, price UsagePriceFunc,
	quotaPrice func(UsageRecord) (int64, int64, bool)) accountUsageContribution {
	var out accountUsageContribution
	if r.Outcome == "running" || r.Outcome != "succeeded" && r.UpstreamSendState != "sent" &&
		r.CostMicros == nil && r.InputTokens == nil && r.OutputTokens == nil {
		return out
	}
	if price != nil {
		out.cost.addValuation(r, price(r))
	} else {
		out.cost = recordedAccountContribution(r.CostMicros, repriced)
	}
	if quotaPrice != nil && quotaEligible(r) {
		out.quota, out.hasQuota = newQuotaUsageCall(r, quotaPrice), true
	}
	return out
}

func recordedAccountContribution(recorded, repriced *int64) UsageCost {
	if recorded != nil {
		return UsageCost{CostMicros: *recorded, PricedRequests: 1}
	}
	if repriced != nil {
		return UsageCost{CostMicros: *repriced, PricedRequests: 1, RepricedRequests: 1, RepricedMicros: *repriced}
	}
	return UsageCost{UnpricedRequests: 1}
}

func applyAccountSnapshotChanges(state *accountSnapshotState, key accountSnapshotKey, data *accountSnapshotChanges) *accountSnapshotState {
	if data.full {
		state = &accountSnapshotState{key: key, records: data.records}
		for _, record := range data.records {
			addAccountContribution(&state.cost, record.cost, 1)
		}
	} else {
		state.applyContributions(data.records)
	}
	if data.full || len(data.records) > 0 {
		state.mergeCalls(data.records)
	}
	state.version = data.version
	return state
}

func (state *accountSnapshotState) applyContributions(records map[int64]accountUsageContribution) {
	for id, record := range records {
		if previous, found := state.records[id]; found {
			addAccountContribution(&state.cost, previous.cost, -1)
		}
		state.records[id] = record
		addAccountContribution(&state.cost, record.cost, 1)
	}
}

func addAccountContribution(total *UsageCost, cost UsageCost, factor int64) {
	total.CostMicros += factor * cost.CostMicros
	total.BaseCostMicros += factor * cost.BaseCostMicros
	total.PricedRequests += factor * cost.PricedRequests
	total.UnpricedRequests += factor * cost.UnpricedRequests
	total.RepricedRequests += factor * cost.RepricedRequests
	total.RepricedMicros += factor * cost.RepricedMicros
}

type accountQuotaCall struct {
	id   int64
	call QuotaUsageCall
}

func (s *accountSnapshotState) mergeCalls(changed map[int64]accountUsageContribution) {
	added := make([]accountQuotaCall, 0, len(changed))
	for id, contribution := range changed {
		if contribution.hasQuota {
			added = append(added, accountQuotaCall{id, contribution.quota})
		}
	}
	sort.Slice(added, func(i, j int) bool { return quotaCallLess(added[i].call, added[j].call) })
	if len(s.calls)+len(added) == 0 {
		return
	}
	calls := make([]QuotaUsageCall, 0, len(s.calls)+len(added))
	ids := make([]int64, 0, cap(calls))
	next := 0
	for i, call := range s.calls {
		if _, replaced := changed[s.callIDs[i]]; replaced {
			continue
		}
		for next < len(added) && quotaCallLess(added[next].call, call) {
			calls, ids = append(calls, added[next].call), append(ids, added[next].id)
			next++
		}
		calls, ids = append(calls, call), append(ids, s.callIDs[i])
	}
	for _, entry := range added[next:] {
		calls, ids = append(calls, entry.call), append(ids, entry.id)
	}
	s.calls, s.callIDs = calls, ids
}

func quotaCallLess(a, b QuotaUsageCall) bool {
	return a.At < b.At || a.At == b.At && a.CompletedAt < b.CompletedAt
}

func (s *accountSnapshotState) snapshot(since, firstOwnAt int64) *AccountUsageSnapshot {
	start := sort.Search(len(s.calls), func(i int) bool { return s.calls[i].At >= since })
	return &AccountUsageSnapshot{Cost: s.cost, FirstOwnAt: firstOwnAt, calls: s.calls[start:]}
}
