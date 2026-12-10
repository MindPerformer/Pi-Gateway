package store

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCachedAccountUsageMatchesUncachedLedger(t *testing.T) {
	for _, current := range []bool{false, true} {
		f := newAccountSnapshotFixture(t, current)
		for _, window := range snapshotWindows() {
			want, err := f.store.LoadAccountUsageSnapshot(t.Context(), 42, window.since, snapshotQuotaPrice)
			requireDataNoError(t, err)
			got, err := f.store.LoadCachedAccountUsageSnapshot(t.Context(), 42, window.since, AccountUsageSnapshotKey{}, snapshotQuotaPrice)
			requireDataNoError(t, err)
			if got.Cost != want.Cost || got.FirstOwnAt != want.FirstOwnAt {
				t.Fatalf("current=%v window=%s cached=%+v uncached=%+v", current, window.name, got, want)
			}
			var gotCalls, wantCalls []QuotaUsageCall
			gotQuota := got.QuotaUsage(window.interval, window.settledBefore, func(c QuotaUsageCall) { gotCalls = append(gotCalls, c) })
			wantQuota := want.QuotaUsage(window.interval, window.settledBefore, func(c QuotaUsageCall) { wantCalls = append(wantCalls, c) })
			assertSnapshotQuotaResult(t, "persistent", gotQuota, wantQuota, gotCalls, wantCalls)
		}
	}
}

func accountCachePair(t *testing.T, opts Options) (*Store, *Store) {
	t.Helper()
	one, err := OpenOptions(opts)
	requireDataNoError(t, err)
	t.Cleanup(func() { _ = one.Close() })
	two, err := OpenOptions(opts)
	requireDataNoError(t, err)
	t.Cleanup(func() { _ = two.Close() })
	return one, two
}

func TestAccountUsageCacheSQLiteRemoteChanges(t *testing.T) {
	one, two := accountCachePair(t, Options{Path: storeTestPath(t)})
	exerciseAccountUsageCacheChanges(t, one, two)
}

func TestAccountUsageCachePostgresRemoteChanges(t *testing.T) {
	one, two := accountCachePair(t, postgresPricingTestOptions(t))
	exerciseAccountUsageCacheChanges(t, one, two)
	exerciseAccountUsageConcurrentSettlements(t, one, two)
}

func installAccountCachePrice(s *Store, priced *atomic.Int64) {
	s.SetUsagePricing(func(ctx context.Context) (UsagePriceFunc, error) {
		settings, err := s.LoadSettings(ctx, nil)
		if err != nil {
			return nil, err
		}
		overrides := map[string]int64{}
		_ = json.Unmarshal([]byte(settings.PricingOverridesJSON), &overrides)
		factor := max(1, overrides["known"])
		return func(r UsageRecord) UsageValuation {
			priced.Add(1)
			if r.InputTokens == nil || r.OutputTokens == nil {
				return UsageValuation{}
			}
			return UsageValuation{CostMicros: usageInt((*r.InputTokens + *r.OutputTokens) * factor)}
		}, nil
	})
}

func cachedAccount(t *testing.T, s *Store, accountID int64) *AccountUsageSnapshot {
	t.Helper()
	out, err := s.LoadCachedAccountUsageSnapshot(t.Context(), accountID, 0, AccountUsageSnapshotKey{}, snapshotQuotaPrice)
	requireDataNoError(t, err)
	return out
}

func requireAccountCacheAmount(t *testing.T, s *Store, accountID, want int64) *AccountUsageSnapshot {
	t.Helper()
	out := cachedAccount(t, s, accountID)
	if out.Cost.CostMicros != want {
		t.Fatalf("account %d cost=%d want=%d", accountID, out.Cost.CostMicros, want)
	}
	return out
}

func exerciseAccountUsageCacheChanges(t *testing.T, reader, writer *Store) {
	t.Helper()
	var priced atomic.Int64
	installAccountCachePrice(reader, &priced)
	late := snapshotUsage(50, "late-lower-id")
	lateID, err := writer.StartUsageRecord(t.Context(), &late)
	requireDataNoError(t, err)
	r := snapshotUsage(100, "initial")
	id := finishTestUsage(t, writer, r)
	before := requireAccountCacheAmount(t, reader, 42, 12)
	beforeQuota := before.QuotaUsage(UsageRange{}, 0, nil)
	for range 3 {
		requireAccountCacheAmount(t, reader, 42, 12)
	}
	if priced.Load() != 1 {
		t.Fatalf("unchanged history was repriced: %d rows", priced.Load())
	}
	_, err = writer.ExecContext(t.Context(), `UPDATE usage_records SET output_tokens=102 WHERE id=?`, id)
	requireDataNoError(t, err)
	requireAccountCacheAmount(t, reader, 42, 112)
	if priced.Load() != 2 {
		t.Fatalf("one remote correction priced %d rows, want total 2", priced.Load())
	}
	late.Outcome, late.CompletedAt = "succeeded", 150
	requireDataNoError(t, writer.FinishUsageRecord(t.Context(), lateID, &late))
	requireAccountCacheAmount(t, reader, 42, 124)
	if priced.Load() != 3 {
		t.Fatal("late lower-ID completion did not use one delta")
	}
	r.AccountID, r.OutputTokens = 43, usageInt(202)
	requireDataNoError(t, writer.FinishUsageRecord(t.Context(), id, &r))
	requireAccountCacheAmount(t, reader, 42, 224)
	if priced.Load() != 4 {
		t.Fatal("refinish did not replace its persisted account contribution")
	}
	if before.Cost.CostMicros != 12 || !reflect.DeepEqual(beforeQuota, before.QuotaUsage(UsageRange{}, 0, nil)) {
		t.Fatal("delta update mutated an already-returned snapshot")
	}
	exerciseAccountCacheRemoteSettings(t, reader, writer)
	exerciseAccountCacheMovesAndDeletes(t, reader, writer, id, lateID)
}

func exerciseAccountCacheRemoteSettings(t *testing.T, reader, writer *Store) {
	t.Helper()
	epoch := reader.UsageViewEpoch()
	settings, err := writer.LoadSettings(t.Context(), nil)
	requireDataNoError(t, err)
	settings.PricingOverridesJSON = `{"known":2}`
	requireDataNoError(t, writer.SaveSettings(t.Context(), settings))
	if reader.UsageViewEpoch() != epoch {
		t.Fatal("test unexpectedly used a local settings invalidation")
	}
	requireAccountCacheAmount(t, reader, 42, 448)
}

func exerciseAccountCacheMovesAndDeletes(t *testing.T, reader, writer *Store, id, lateID int64) {
	t.Helper()
	requireAccountCacheAmount(t, reader, 43, 0)
	_, err := writer.ExecContext(t.Context(), `UPDATE usage_records SET account_id=43 WHERE id=?`, id)
	requireDataNoError(t, err)
	requireAccountCacheAmount(t, reader, 42, 24)
	requireAccountCacheAmount(t, reader, 43, 424)
	_, err = writer.ExecContext(t.Context(), `DELETE FROM usage_records WHERE id=?`, id)
	requireDataNoError(t, err)
	requireAccountCacheAmount(t, reader, 43, 0)
	_, err = writer.ExecContext(t.Context(), `UPDATE usage_records SET outcome='running' WHERE id=?`, lateID)
	requireDataNoError(t, err)
	requireAccountCacheAmount(t, reader, 42, 0)
	if cachedAccount(t, reader, 43).FirstOwnAt != 0 {
		t.Fatal("remote disappearance of global coverage remained cached")
	}
}

func exerciseAccountUsageConcurrentSettlements(t *testing.T, reader, writer *Store) {
	t.Helper()
	const count = 12
	ids := make([]int64, count)
	for i := range ids {
		r := snapshotUsage(int64(1000+i), "concurrent")
		r.AccountID = 44
		var err error
		ids[i], err = writer.StartUsageRecord(t.Context(), &r)
		requireDataNoError(t, err)
	}
	requireAccountCacheAmount(t, reader, 44, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, count+1)
	for i, id := range ids {
		wg.Go(func() {
			r := snapshotUsage(int64(1000+i), "concurrent")
			r.AccountID = 44
			errs <- writer.FinishUsageRecord(ctx, id, &r)
		})
	}
	wg.Go(func() {
		for range count {
			if _, err := reader.LoadCachedAccountUsageSnapshot(ctx, 44, 0, AccountUsageSnapshotKey{}, snapshotQuotaPrice); err != nil {
				errs <- err
				return
			}
		}
		errs <- nil
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		requireDataNoError(t, err)
	}
	requireAccountCacheAmount(t, reader, 44, 24*count)
}

func TestAccountUsageCacheHistoricalRepricingAndRetention(t *testing.T) {
	f := newAccountSnapshotFixture(t, false)
	first := cachedAccount(t, f.store, 42)
	_, err := f.store.ExecContext(t.Context(), `UPDATE usage_repriced_costs SET cost_micros=cost_micros+9`)
	requireDataNoError(t, err)
	updated := cachedAccount(t, f.store, 42)
	if updated.Cost.CostMicros != first.Cost.CostMicros+9 {
		t.Fatal("historical repricing missed or overwrote original measured zero")
	}
	_, err = f.store.DeleteUsageRecordsBefore(t.Context(), 180, 100, 1)
	requireDataNoError(t, err)
	got := cachedAccount(t, f.store, 42)
	want, err := f.store.LoadAccountUsageSnapshot(t.Context(), 42, 0, snapshotQuotaPrice)
	requireDataNoError(t, err)
	if got.Cost != want.Cost || !reflect.DeepEqual(got.calls, want.calls) {
		t.Fatal("retention left deleted contributions cached")
	}
}
