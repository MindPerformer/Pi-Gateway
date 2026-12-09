package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"pi-gateway/internal/accounts"
	"pi-gateway/internal/modelpricing"
	"pi-gateway/internal/pricing"
	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

type accountsLatencyFixture struct {
	server   *Server
	store    *store.Store
	accounts []*store.Account
	windows  []quota.Window
	asOf     int64
	now      int64
}

func accountsLatencyStore(tb testing.TB, postgresOnly bool) *store.Store {
	tb.Helper()
	dsn := os.Getenv("PI_GATEWAY_TEST_POSTGRES_DSN")
	if dsn == "" {
		if postgresOnly {
			tb.Skip("PI_GATEWAY_TEST_POSTGRES_DSN is not set")
		}
		st, err := store.Open(filepath.Join(tb.TempDir(), "accounts-latency.db"))
		if err != nil {
			tb.Fatal(err)
		}
		tb.Cleanup(func() { _ = st.Close() })
		return st
	}
	return accountsLatencyPostgresStore(tb, dsn)
}

func accountsLatencyPostgresStore(tb testing.TB, dsn string) *store.Store {
	tb.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		tb.Fatal("invalid PostgreSQL test configuration")
	}
	control := stdlib.OpenDB(*cfg)
	tb.Cleanup(func() { _ = control.Close() })
	schema := "accounts_latency_" + strings.TrimPrefix(store.GenerateKey(), "sk-pi-")
	if _, err := control.ExecContext(context.Background(), "CREATE SCHEMA "+schema); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _, _ = control.Exec("DROP SCHEMA " + schema + " CASCADE") })
	cfg.RuntimeParams["search_path"] = schema
	registered := stdlib.RegisterConnConfig(cfg)
	tb.Cleanup(func() { stdlib.UnregisterConnConfig(registered) })
	st, err := store.OpenOptions(store.Options{Driver: "postgres", DSN: registered})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = st.Close() })
	return st
}

func newAccountsLatencyFixture(tb testing.TB, st *store.Store, rows int) *accountsLatencyFixture {
	tb.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	prices, err := modelpricing.New(context.Background(), st, modelpricing.Options{Logger: logger})
	if err != nil {
		tb.Fatal(err)
	}
	now := time.Now().UnixMilli()
	f := &accountsLatencyFixture{store: st, now: now, asOf: now - 1000}
	f.server = New(Options{Store: st, Accounts: accounts.New(st, nil, nil, accounts.Options{Logger: logger}), Pricing: prices, Logger: logger})
	f.windows = []quota.Window{
		{LimitID: "codex", Role: "primary", Kind: quota.KindShortTerm, UsedPercent: 25, WindowSeconds: 18000, ResetAt: now + int64(4*time.Hour/time.Millisecond)},
		{LimitID: "codex", Role: "secondary", Kind: quota.KindWeekly, UsedPercent: 25, WindowSeconds: 604800, ResetAt: now + int64(6*24*time.Hour/time.Millisecond)},
	}
	for i := 0; i < 2; i++ {
		a := seedAccountsLatencyAccount(tb, f, i)
		seedAccountsLatencyRows(tb, f, a.ID, rows)
		f.accounts = append(f.accounts, a)
	}
	// Coverage predates both quota windows; this makes GET's estimate-save path
	// reachable without fabricating a complete provider history.
	if _, err := st.ExecContext(context.Background(), `INSERT INTO usage_records
		(request_id,account_id,model,outcome,input_tokens,output_tokens,cost_micros,started_at,completed_at)
		VALUES('coverage',?,'gpt-6.1-sol','succeeded',0,0,0,?,?)`, f.accounts[0].ID, now-int64(25*time.Hour/time.Millisecond), now-int64(25*time.Hour/time.Millisecond)); err != nil {
		tb.Fatal(err)
	}
	return f
}

func seedAccountsLatencyAccount(tb testing.TB, f *accountsLatencyFixture, index int) *store.Account {
	tb.Helper()
	a := &store.Account{Name: fmt.Sprintf("latency-%d", index), AccountID: fmt.Sprintf("latency-%d", index), Enabled: index == 0}
	if err := f.store.CreateAccount(context.Background(), a); err != nil {
		tb.Fatal(err)
	}
	a.CodexRefreshToken, a.CodexAccountID = "fixture-refresh", "fixture-codex"
	snapshot := quota.Snapshot{Report: &quota.Report{FetchedAt: f.asOf, Windows: f.windows}}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		tb.Fatal(err)
	}
	a.QuotaJSON, a.QuotaUpdatedAt = string(raw), f.asOf
	if _, err := f.store.ExecContext(context.Background(), `UPDATE accounts SET
		codex_refresh_token=?,codex_account_id=?,quota_json=?,quota_updated_at=? WHERE id=?`,
		a.CodexRefreshToken, a.CodexAccountID, a.QuotaJSON, a.QuotaUpdatedAt, a.ID); err != nil {
		tb.Fatal(err)
	}
	return a
}

func seedAccountsLatencyRows(tb testing.TB, f *accountsLatencyFixture, accountID int64, rows int) {
	tb.Helper()
	details := pricing.BuiltinSnapshot().ExplainAt("gpt-6.1-sol", "priority", nil, 10000, 8000, 0, 1000, time.UnixMilli(f.now))
	raw, err := json.Marshal(details)
	if err != nil {
		tb.Fatal(err)
	}
	_, err = f.store.ExecContext(context.Background(), `WITH RECURSIVE numbers(n) AS
		(SELECT 1 UNION ALL SELECT n+1 FROM numbers WHERE n<?)
		INSERT INTO usage_records(request_id,account_id,model,requested_service_tier,service_tier,billing_details,
		outcome,status_code,upstream_send_state,input_tokens,cached_tokens,cache_write_tokens,output_tokens,cost_micros,started_at,completed_at)
		SELECT ? || CAST(n AS TEXT),?,'gpt-6.1-sol','priority','priority',?,'succeeded',200,'sent',10000,8000,0,1000,29600,
		CAST(? AS BIGINT)+n,CAST(? AS BIGINT)+n+1 FROM numbers`, rows, fmt.Sprintf("latency-%d-", accountID), accountID, string(raw), f.now-3_600_000, f.now-3_600_000)
	if err != nil {
		tb.Fatal(err)
	}
}

type accountsLatencyResult struct {
	response *httptest.ResponseRecorder
	elapsed  time.Duration
}

func accountsLatencyRequest(ctx context.Context, s *Server) accountsLatencyResult {
	r := httptest.NewRequest(http.MethodGet, "/api/accounts", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	started := time.Now()
	s.handleListAccounts(w, r)
	return accountsLatencyResult{response: w, elapsed: time.Since(started)}
}

// A list read must not queue behind an account writer merely to persist an
// unchanged quota estimate. The two-second observation bound is not a sleep:
// successful reads finish immediately while the row remains locked.
func TestAccountsListPostgresDoesNotWaitForAccountWriter(t *testing.T) {
	st := accountsLatencyStore(t, true)
	f := newAccountsLatencyFixture(t, st, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := st.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, st.Rebind("UPDATE accounts SET updated_at=updated_at WHERE id=?"), f.accounts[0].ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan accountsLatencyResult, 1)
	go func() { done <- accountsLatencyRequest(ctx, f.server) }()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case result := <-done:
		assertAccountsLatencyResult(t, result)
		t.Logf("GET /api/accounts finished with the account row still locked: %s", result.elapsed)
	case <-timer.C:
		t.Logf("blocked handler stack:\n%s", accountsLatencyHandlerStack())
		logAccountsLatencyLockWaits(t, st)
		released := time.Now()
		if err := tx.Rollback(); err != nil && err != sql.ErrTxDone {
			t.Fatal(err)
		}
		select {
		case result := <-done:
			assertAccountsLatencyResult(t, result)
			t.Errorf("GET /api/accounts waited for writer: total=%s, after unlock=%s", result.elapsed, time.Since(released))
		case <-ctx.Done():
			t.Fatal("account list did not finish after releasing the writer")
		}
	}
}

func assertAccountsLatencyResult(t *testing.T, result accountsLatencyResult) {
	t.Helper()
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
		t.Fatalf("accounts list lost enabled or disabled account: %d", len(body.Accounts))
	}
	for _, a := range body.Accounts {
		if a.Quota.Cost == nil || a.Quota.Cost.CostMicros <= 0 || len(a.Quota.WindowCosts) != 2 {
			t.Fatalf("accounts list omitted usage or quota windows for account %d", a.ID)
		}
		assertAccountsLatencyWindows(t, a)
	}
}

func assertAccountsLatencyWindows(t *testing.T, a accountView) {
	t.Helper()
	for _, window := range a.Quota.WindowCosts {
		if window.EstimatedTotalUSD == nil || *window.EstimatedTotalUSD <= 0 {
			t.Fatalf("accounts list omitted the current estimate for account %d window %s", a.ID, window.Role)
		}
	}
}

func accountsLatencyHandlerStack() string {
	buffer := make([]byte, 1<<20)
	buffer = buffer[:runtime.Stack(buffer, true)]
	for _, stack := range strings.Split(string(buffer), "\n\n") {
		if strings.Contains(stack, "handleListAccounts") {
			return stack
		}
	}
	return "handler stack unavailable"
}

func logAccountsLatencyLockWaits(t *testing.T, st *store.Store) {
	t.Helper()
	rows, err := st.QueryContext(t.Context(), `SELECT wait_event_type,wait_event FROM pg_stat_activity
		WHERE datname=current_database() AND pid<>pg_backend_pid() AND state='active' AND wait_event_type='Lock'`)
	if err != nil {
		t.Logf("PostgreSQL wait diagnostics: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var kind, event string
		if err := rows.Scan(&kind, &event); err == nil {
			t.Logf("PostgreSQL blocked request: wait_event_type=%s wait_event=%s", kind, event)
		}
	}
}

func BenchmarkAccountsListValuation(b *testing.B) {
	for _, rows := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("rows_per_account=%d", rows), func(b *testing.B) {
			f := newAccountsLatencyFixture(b, accountsLatencyStore(b, false), rows)
			logAccountsLatencyQueryPlans(b, f)
			b.Run("all_history_one_account", func(b *testing.B) { benchmarkAccountsAllHistory(b, f) })
			b.Run("short_window_one_account", func(b *testing.B) { benchmarkAccountsQuotaWindow(b, f, 0) })
			b.Run("weekly_window_one_account", func(b *testing.B) { benchmarkAccountsQuotaWindow(b, f, 1) })
			b.Run("GET_two_accounts_cold", func(b *testing.B) { benchmarkAccountsEndpointCold(b, f) })
			b.Run("GET_two_accounts_hot", func(b *testing.B) { benchmarkAccountsEndpointHot(b, f) })
		})
	}
}

func logAccountsLatencyQueryPlans(b *testing.B, f *accountsLatencyFixture) {
	b.Helper()
	if f.store.Driver() != "postgres" || !testing.Verbose() {
		return
	}
	if _, err := f.store.ExecContext(b.Context(), "ANALYZE usage_records"); err != nil {
		b.Fatal(err)
	}
	// Match the valuation projection rather than EXPLAINing a cheaper count-only
	// query. These plans are diagnostics; no planner-specific shape is asserted.
	projection := `SELECT id,api_key_id,account_id,model,requested_service_tier,service_tier,billing_details,
		outcome,status_code,upstream_send_state,input_tokens,cached_tokens,cache_write_tokens,output_tokens,
		cost_micros,started_at,completed_at FROM usage_records WHERE account_id=?`
	consumed := ` AND outcome<>'running' AND (outcome='succeeded' OR upstream_send_state='sent'
		OR cost_micros IS NOT NULL OR input_tokens IS NOT NULL OR output_tokens IS NOT NULL)`
	logAccountsLatencyPlan(b, f.store, "global_coverage", `SELECT coalesce(min(started_at),0) FROM usage_records WHERE outcome<>'running'`)
	logAccountsLatencyPlan(b, f.store, "all_history", projection+consumed, f.accounts[0].ID)
	windowQuery := projection + consumed + ` AND started_at>=? AND started_at<? AND completed_at<=?
		AND NOT (outcome='failed' AND (upstream_send_state='not_sent' OR status_code>=400))`
	for _, window := range f.windows {
		logAccountsLatencyPlan(b, f.store, window.Role, windowQuery,
			f.accounts[0].ID, window.ResetAt-window.WindowSeconds*1000, f.asOf, f.asOf)
	}
}

func logAccountsLatencyPlan(b *testing.B, st *store.Store, name, query string, args ...any) {
	b.Helper()
	rows, err := st.QueryContext(b.Context(), "EXPLAIN (ANALYZE, BUFFERS) "+query, args...)
	if err != nil {
		b.Fatal(err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			b.Fatal(err)
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		b.Fatal(err)
	}
	b.Logf("PostgreSQL %s plan:\n%s", name, strings.Join(lines, "\n"))
}

func benchmarkAccountsAllHistory(b *testing.B, f *accountsLatencyFixture) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		cost, err := f.store.AccountUsageCost(b.Context(), f.accounts[0].ID, store.UsageRange{}, 0)
		if err != nil || cost == nil || cost.CostMicros <= 0 {
			b.Fatalf("account cost: %v", err)
		}
	}
}

func benchmarkAccountsQuotaWindow(b *testing.B, f *accountsLatencyFixture, index int) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		cost := f.server.buildQuotaWindowCostForReport(b.Context(), f.accounts[0].ID, f.windows[index],
			&quota.Report{FetchedAt: f.asOf, Windows: f.windows}, f.asOf, f.now, f.accounts[0].CodexRefreshToken)
		if cost.Usage == nil || cost.Usage.CostMicros <= 0 {
			b.Fatalf("window cost: %s", cost.UnavailableReason)
		}
	}
}

func benchmarkAccountsEndpointCold(b *testing.B, f *accountsLatencyFixture) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		f.server.quotaViews.mu.Lock()
		clear(f.server.quotaViews.entries)
		f.server.quotaViews.mu.Unlock()
		b.StartTimer()
		benchmarkAccountsEndpointRequest(b, f)
	}
}

func benchmarkAccountsEndpointHot(b *testing.B, f *accountsLatencyFixture) {
	benchmarkAccountsEndpointRequest(b, f)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchmarkAccountsEndpointRequest(b, f)
	}
}

func benchmarkAccountsEndpointRequest(b *testing.B, f *accountsLatencyFixture) {
	b.Helper()
	result := accountsLatencyRequest(b.Context(), f.server)
	if result.response.Code != http.StatusOK {
		b.Fatalf("accounts status=%d", result.response.Code)
	}
}
