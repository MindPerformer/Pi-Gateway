package store

import (
	"cmp"
	"context"
	"reflect"
	"slices"
	"testing"
)

type accountSnapshotRow struct {
	record UsageRecord
	tokens int64
}

type accountSnapshotFixture struct {
	store *Store
	calls map[int64]QuotaUsageCall
}

func snapshotUsage(at int64, name string) UsageRecord {
	return UsageRecord{RequestID: name, AccountID: 42, Model: "known", Outcome: "succeeded", StatusCode: 200,
		UpstreamSendState: "sent", InputTokens: usageInt(10), CachedTokens: usageInt(0), CacheWriteTokens: usageInt(0),
		OutputTokens: usageInt(2), CostMicros: usageInt(7), StartedAt: at, CompletedAt: at + 10}
}

func accountSnapshotRows() []accountSnapshotRow {
	rows := []accountSnapshotRow{}
	for _, at := range []int64{99, 100, 150, 151, 155, 160, 199, 200, 201} {
		rows = append(rows, accountSnapshotRow{record: snapshotUsage(at, "boundary"), tokens: 12})
	}
	rows[2].record.CompletedAt, rows[3].record.CompletedAt = 300, 301
	rows[4].record.CostMicros, rows[5].record.CostMicros = nil, nil
	return append(rows, snapshotOutcomeRows()...)
}

func snapshotOutcomeRows() []accountSnapshotRow {
	rows := []accountSnapshotRow{}
	for _, at := range []int64{110, 111, 112, 113, 114, 115, 116, 117, 118, 120, 121, 122, 123, 124} {
		rows = append(rows, accountSnapshotRow{record: snapshotUsage(at, "outcome"), tokens: 12})
	}
	for i := 0; i < 3; i++ {
		rows[i].record.Outcome, rows[i].record.StatusCode = "cancelled", 499
	}
	for _, i := range []int{1, 2} {
		rows[i].record.InputTokens, rows[i].record.OutputTokens, rows[i].record.CostMicros = nil, nil, nil
		rows[i].tokens = 0
	}
	rows[2].record.UpstreamSendState = "not_sent"
	rows[3].record.OutputTokens, rows[3].record.CostMicros, rows[3].tokens = nil, nil, 10
	rows[4].record.Outcome, rows[4].record.InputTokens, rows[4].record.CostMicros = "incomplete", nil, nil
	rows[4].tokens = 2
	for i := 5; i < 9; i++ {
		rows[i].record.Outcome = "failed"
	}
	rows[5].record.StatusCode = 400
	rows[6].record.StatusCode, rows[6].record.UpstreamSendState = 500, "not_sent"
	rows[7].record.StatusCode = 399
	rows[8].record.UpstreamSendState = "not_sent"
	setSnapshotCacheRows(rows[9:12])
	rows[12].record.Model, rows[12].record.CostMicros = "unknown", nil
	rows[13].record.InputTokens, rows[13].record.CachedTokens = usageInt(100), usageInt(20)
	rows[13].record.CacheWriteTokens, rows[13].record.OutputTokens, rows[13].tokens = usageInt(10), usageInt(30), 100
	return rows
}

func setSnapshotCacheRows(rows []accountSnapshotRow) {
	for i := range rows {
		rows[i].record.OutputTokens, rows[i].tokens = usageInt(0), 0
	}
	rows[0].record.InputTokens, rows[0].record.CachedTokens = usageInt(100), usageInt(100)
	rows[1].record.InputTokens, rows[1].record.CacheWriteTokens = usageInt(100), usageInt(100)
	rows[2].record.InputTokens, rows[2].record.CostMicros = usageInt(0), usageInt(0)
}

func newAccountSnapshotFixture(t *testing.T, currentPrices bool) accountSnapshotFixture {
	t.Helper()
	f := accountSnapshotFixture{store: openTestStore(t), calls: map[int64]QuotaUsageCall{}}
	for _, row := range accountSnapshotRows() {
		finishTestUsage(t, f.store, row.record)
		cost, base, ok := snapshotQuotaPrice(row.record)
		f.calls[row.record.StartedAt] = QuotaUsageCall{At: row.record.StartedAt, CompletedAt: row.record.CompletedAt,
			Tokens: row.tokens, CostMicros: cost, BaseCostMicros: base, StatusCode: row.record.StatusCode,
			Succeeded: row.record.Outcome == "succeeded", Billable: true, Priced: ok}
	}
	seedSnapshotCoverage(t, f.store)
	seedSnapshotRepricing(t, f.store)
	if currentPrices {
		f.store.SetUsagePricing(func(context.Context) (UsagePriceFunc, error) { return snapshotCurrentPrice, nil })
	}
	return f
}

func seedSnapshotCoverage(t *testing.T, s *Store) {
	t.Helper()
	other := snapshotUsage(5, "other-account-global-coverage")
	other.AccountID = 43
	finishTestUsage(t, s, other)
	for _, at := range []int64{1, 180} {
		r := snapshotUsage(at, "running-must-not-count")
		if _, err := s.StartUsageRecord(t.Context(), &r); err != nil {
			t.Fatal(err)
		}
	}
}

func seedSnapshotRepricing(t *testing.T, s *Store) {
	t.Helper()
	records, _, err := s.ListUsageRepricingRecords(t.Context(), UsageFilter{AccountID: 42}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var updates []UsageRepricingUpdate
	for _, r := range records {
		if r.StartedAt == 155 || r.StartedAt == 160 {
			updates = append(updates, UsageRepricingUpdate{Record: r, CostMicros: 123, PriceVersion: "fixture",
				RateSnapshot: `{"input":1}`, CostSource: "historical_estimate:fixture"})
		}
	}
	result, err := s.ApplyUsageRepricing(t.Context(), "snapshot-fixture", updates, nil)
	if err != nil || result.Updated != 2 {
		t.Fatalf("seed repricing: result=%+v err=%v", result, err)
	}
	// An authoritative zero must still win over its older historical estimate.
	if _, err := s.ExecContext(t.Context(), `UPDATE usage_records SET cost_micros=0 WHERE account_id=42 AND started_at=160`); err != nil {
		t.Fatal(err)
	}
}

func snapshotQuotaPrice(r UsageRecord) (int64, int64, bool) {
	if r.Model == "unknown" || r.InputTokens == nil || r.OutputTokens == nil {
		return 0, 0, false
	}
	return 1000 + r.StartedAt, 500 + r.StartedAt, true
}

func snapshotCurrentPrice(r UsageRecord) UsageValuation {
	if _, _, ok := snapshotQuotaPrice(r); !ok {
		return UsageValuation{}
	}
	return UsageValuation{CostMicros: usageInt(2000 + r.StartedAt), BaseCostMicros: usageInt(1000 + r.StartedAt)}
}

type accountSnapshotWindow struct {
	name          string
	since         int64
	interval      UsageRange
	settledBefore int64
}

func snapshotWindows() []accountSnapshotWindow {
	return []accountSnapshotWindow{
		{name: "all_retained"},
		{name: "bounded", since: 100, interval: UsageRange{Start: 100, End: 200}},
		{name: "start_inclusive", since: 100, interval: UsageRange{Start: 100, End: 101}},
		{name: "end_exclusive", since: 99, interval: UsageRange{Start: 199, End: 200}},
		{name: "pure_cache_write_and_zero", since: 100, interval: UsageRange{Start: 120, End: 123}},
		{name: "cancel_without_usage", since: 100, interval: UsageRange{Start: 111, End: 112}},
		{name: "failed_status_and_send_state", since: 100, interval: UsageRange{Start: 115, End: 119}},
		{name: "settled_at_boundary", since: 100, interval: UsageRange{Start: 150, End: 152}, settledBefore: 300},
		{name: "not_yet_settled", since: 100, interval: UsageRange{Start: 150, End: 152}, settledBefore: 299},
		{name: "settled_after_boundary", since: 150, interval: UsageRange{Start: 150, End: 152}, settledBefore: 301},
		{name: "empty_window", since: 200, interval: UsageRange{Start: 200, End: 200}},
		{name: "reversed_window", since: 200, interval: UsageRange{Start: 200, End: 100}},
	}
}

func TestAccountUsageSnapshotMatchesOriginalQueries(t *testing.T) {
	for _, mode := range []struct {
		name    string
		current bool
	}{{"current_prices", true}, {"recorded_and_repriced", false}} {
		t.Run(mode.name, func(t *testing.T) {
			f := newAccountSnapshotFixture(t, mode.current)
			assertSnapshotRecordedPrecedence(t, f.store, mode.current)
			for _, window := range snapshotWindows() {
				t.Run(window.name, func(t *testing.T) { assertAccountSnapshotWindow(t, f, window) })
			}
			t.Run("no_quota_pricer", func(t *testing.T) { assertAccountSnapshotCostOnly(t, f.store) })
		})
	}
}

func assertAccountSnapshotWindow(t *testing.T, f accountSnapshotFixture, window accountSnapshotWindow) {
	t.Helper()
	priced := map[int64]int{}
	snapshot, err := f.store.LoadAccountUsageSnapshot(t.Context(), 42, window.since, func(r UsageRecord) (int64, int64, bool) {
		priced[r.StartedAt]++
		return snapshotQuotaPrice(r)
	})
	if err != nil {
		t.Fatal(err)
	}
	assertAccountSnapshotTotal(t, f.store, snapshot)
	if snapshot.FirstOwnAt != 5 {
		t.Fatalf("coverage must include other accounts and exclude running rows: %d", snapshot.FirstOwnAt)
	}
	var wantCalls, gotCalls, uncachedCalls []QuotaUsageCall
	want, err := f.store.AccountQuotaUsage(t.Context(), 42, window.interval, window.settledBefore,
		func(r UsageRecord) (int64, int64, bool) {
			wantCalls = append(wantCalls, f.calls[r.StartedAt])
			return snapshotQuotaPrice(r)
		})
	if err != nil {
		t.Fatal(err)
	}
	got := snapshot.QuotaUsage(window.interval, window.settledBefore, func(c QuotaUsageCall) { gotCalls = append(gotCalls, c) })
	uncached, err := f.store.AccountQuotaCalls(t.Context(), 42, window.interval, window.settledBefore, snapshotQuotaPrice,
		func(c QuotaUsageCall) { uncachedCalls = append(uncachedCalls, c) })
	if err != nil {
		t.Fatal(err)
	}
	assertSnapshotQuotaResult(t, "snapshot", got, want, gotCalls, wantCalls)
	assertSnapshotQuotaResult(t, "uncached", uncached, want, uncachedCalls, wantCalls)
	assertSnapshotPricedOnce(t, priced)
}

func assertAccountSnapshotTotal(t *testing.T, s *Store, snapshot *AccountUsageSnapshot) {
	t.Helper()
	want, err := s.AccountUsageCost(t.Context(), 42, UsageRange{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Cost != *want {
		t.Fatalf("total changed: got=%+v want=%+v", snapshot.Cost, *want)
	}
}

func assertSnapshotQuotaResult(t *testing.T, name string, got, want *QuotaUsageCost, gotCalls, wantCalls []QuotaUsageCall) {
	t.Helper()
	if *got != *want {
		t.Errorf("%s quota changed: got=%+v want=%+v", name, *got, *want)
	}
	byTime := func(a, b QuotaUsageCall) int { return cmp.Compare(a.At, b.At) }
	slices.SortFunc(gotCalls, byTime)
	slices.SortFunc(wantCalls, byTime)
	if !reflect.DeepEqual(gotCalls, wantCalls) {
		t.Errorf("%s callbacks changed: got=%+v want=%+v", name, gotCalls, wantCalls)
	}
}

func assertSnapshotPricedOnce(t *testing.T, counts map[int64]int) {
	t.Helper()
	for at, count := range counts {
		if count != 1 {
			t.Errorf("quota row at %d priced %d times", at, count)
		}
	}
}

func assertAccountSnapshotCostOnly(t *testing.T, s *Store) {
	t.Helper()
	snapshot, err := s.LoadAccountUsageSnapshot(t.Context(), 42, 200, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertAccountSnapshotTotal(t, s, snapshot)
	if len(snapshot.calls) != 0 || snapshot.FirstOwnAt != 0 {
		t.Fatal("a total-only snapshot retained quota history")
	}
}

func assertSnapshotRecordedPrecedence(t *testing.T, s *Store, current bool) {
	t.Helper()
	for _, at := range []int64{155, 160} {
		want := UsageCost{CostMicros: 123, PricedRequests: 1, RepricedRequests: 1, RepricedMicros: 123}
		if at == 160 {
			want = UsageCost{PricedRequests: 1}
		}
		if current {
			want = UsageCost{CostMicros: 2000 + at, BaseCostMicros: 1000 + at, PricedRequests: 1,
				RepricedRequests: 1, RepricedMicros: 2000 + at}
		}
		got, err := s.AccountUsageCost(t.Context(), 42, UsageRange{Start: at, End: at + 1}, 0)
		if err != nil || *got != want {
			t.Fatalf("recorded/current price precedence at %d: got=%+v want=%+v err=%v", at, got, want, err)
		}
	}
}


// BenchmarkAccountUsageSnapshotQuotaUsage measures a short rolling quota
// window against a long retained account history. The lookup should visit
// only the matching time slice, not every retained call.
func BenchmarkAccountUsageSnapshotQuotaUsage(b *testing.B) {
	const count = 100_000
	const minute = int64(60_000)
	snapshot := &AccountUsageSnapshot{calls: make([]QuotaUsageCall, count)}
	for i := range snapshot.calls {
		at := int64(i) * minute
		snapshot.calls[i] = QuotaUsageCall{
			At: at, CompletedAt: at + 1, Succeeded: true, Billable: true,
			Priced: true, CostMicros: 10, BaseCostMicros: 5,
		}
	}
	start := int64(count-300) * minute
	interval := UsageRange{Start: start, End: start + 300*minute}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got := snapshot.QuotaUsage(interval, 0, nil)
		if got.Usage.PricedRequests != 300 || got.Usage.CostMicros != 3000 {
			b.Fatalf("unexpected window aggregate: %+v", got)
		}
	}
}

func TestAccountUsageRevisionUsesPersistedAccount(t *testing.T) {
	s := openTestStore(t)
	r := snapshotUsage(100, "settlement-account")
	id, err := s.StartUsageRecord(t.Context(), &r)
	if err != nil {
		t.Fatal(err)
	}
	own, other := s.AccountUsageRevision(42), s.AccountUsageRevision(43)
	r.AccountID = 43 // Finish updates the existing row, not its account.
	r.Outcome = "succeeded"
	r.CompletedAt = 110
	if err := s.FinishUsageRecord(t.Context(), id, &r); err != nil {
		t.Fatal(err)
	}
	if s.AccountUsageRevision(42) == own || s.AccountUsageRevision(43) != other {
		t.Fatal("settlement did not invalidate the persisted account")
	}
}
