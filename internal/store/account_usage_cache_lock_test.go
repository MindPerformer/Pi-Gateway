package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// A repricing batch must acquire its usage rows before taking an account's
// revision lock. Otherwise its first insert holds the revision while its next
// row waits for a concurrent settlement, which in turn needs that revision.
func TestAccountUsageCachePostgresRepricingDoesNotDeadlockSettlement(t *testing.T) {
	s, err := OpenOptions(postgresPricingTestOptions(t))
	requireDataNoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	seedStoreRepricing(t, s)
	second := seedStoreRepricing(t, s)
	updates := storeRepricingUpdates(t, s)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	settlement, err := s.DB().BeginTx(ctx, nil)
	requireDataNoError(t, err)
	defer settlement.Rollback()
	var holderPID, lockedID int64
	requireDataNoError(t, settlement.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&holderPID))
	requireDataNoError(t, settlement.QueryRowContext(ctx, s.Rebind(`SELECT id FROM usage_records WHERE id=? FOR UPDATE`), second).Scan(&lockedID))
	if lockedID != second {
		t.Fatal("did not hold the intended settlement row")
	}

	type outcome struct {
		result UsageRepricingResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := s.ApplyUsageRepricing(ctx, "concurrent-repricing", updates, nil)
		done <- outcome{result, err}
	}()
	awaitAccountUsageBlockedWriter(t, ctx, s, holderPID)

	// The batch is now waiting for this transaction's usage row. An identical
	// settlement still executes the change-index trigger, while retaining the
	// original preview fingerprint so both operations should commit successfully.
	_, err = settlement.ExecContext(ctx, s.Rebind(`UPDATE usage_records SET output_tokens=output_tokens WHERE id=?`), second)
	if err != nil {
		t.Fatalf("settlement and repricing formed a lock cycle: %v", err)
	}
	requireDataNoError(t, settlement.Commit())
	select {
	case result := <-done:
		if result.err != nil || result.result.Updated != 2 {
			t.Fatalf("repricing failed after the settlement committed: %+v %v", result.result, result.err)
		}
	case <-ctx.Done():
		t.Fatal("repricing stayed blocked after the settlement committed")
	}
	got := cachedAccount(t, s, 1)
	if got.Cost.CostMicros != 246 || got.Cost.RepricedRequests != 2 {
		t.Fatalf("concurrent writes lost historical prices: %+v", got.Cost)
	}
}

func awaitAccountUsageBlockedWriter(t *testing.T, ctx context.Context, s *Store, holderPID int64) {
	t.Helper()
	awaitAccountUsageBlockedWriters(t, ctx, s, holderPID, 1)
}

func awaitAccountUsageBlockedWriters(t *testing.T, ctx context.Context, s *Store, holderPID int64, want int) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked int
		err := s.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type='Lock' AND ?=ANY(pg_blocking_pids(pid))`, holderPID).Scan(&blocked)
		requireDataNoError(t, err)
		if blocked >= want {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("repricing did not reach the held settlement row")
		}
	}
}

func TestAccountUsageCachePostgresDisjointRepricingBatches(t *testing.T) {
	s, err := OpenOptions(postgresPricingTestOptions(t))
	requireDataNoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	updates := seedDisjointAccountRepricing(t, s)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	createAccountRepricingGate(t, s, updates[1].Record.ID, updates[3].Record.ID)
	gate, err := s.DB().BeginTx(ctx, nil)
	requireDataNoError(t, err)
	defer gate.Rollback()
	var holderPID int64
	requireDataNoError(t, gate.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&holderPID))
	for _, index := range []int{1, 3} {
		_, err := gate.ExecContext(ctx, s.Rebind(`SELECT pg_advisory_xact_lock(1805047123,CAST(? AS INTEGER))`), updates[index].Record.ID)
		requireDataNoError(t, err)
	}
	done := make(chan error, 2)
	for _, batch := range [][]UsageRepricingUpdate{updates[:2], updates[2:]} {
		go func() {
			result, err := s.ApplyUsageRepricing(ctx, "disjoint-batches", batch, nil)
			if err == nil && result.Updated != 2 {
				err = fmt.Errorf("repriced %d rows, want 2", result.Updated)
			}
			done <- err
		}()
	}
	// The original order is account A -> B in one batch and B -> A in the
	// other, with no shared usage rows. Test-only advisory gates make both
	// batches reach their designated insert before either can continue.
	awaitAccountUsageBlockedWriters(t, ctx, s, holderPID, 2)
	requireDataNoError(t, gate.Rollback())
	for range 2 {
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("disjoint batches deadlocked or lost a write: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("disjoint repricing batches stayed blocked after releasing their gates")
		}
	}
	if updates[2].Record.AccountID != 2 || updates[3].Record.AccountID != 1 {
		t.Fatal("repricing reordered the caller's original preview")
	}
	for _, accountID := range []int64{1, 2} {
		got := cachedAccount(t, s, accountID)
		if got.Cost.CostMicros != 246 || got.Cost.RepricedRequests != 2 {
			t.Fatalf("account %d lost a disjoint batch: %+v", accountID, got.Cost)
		}
	}
}

func seedDisjointAccountRepricing(t *testing.T, s *Store) []UsageRepricingUpdate {
	t.Helper()
	for _, accountID := range []int64{1, 2, 2, 1} {
		id := seedStoreRepricing(t, s)
		_, err := s.ExecContext(t.Context(), `UPDATE usage_records SET account_id=? WHERE id=?`, accountID, id)
		requireDataNoError(t, err)
	}
	return storeRepricingUpdates(t, s)
}

func createAccountRepricingGate(t *testing.T, s *Store, first, second int64) {
	t.Helper()
	_, err := s.ExecContext(t.Context(), fmt.Sprintf(`CREATE FUNCTION account_repricing_test_gate() RETURNS trigger LANGUAGE plpgsql AS $gate$
	BEGIN
	 IF NEW.usage_record_id IN (%d,%d) THEN
	  PERFORM pg_advisory_xact_lock(1805047123,NEW.usage_record_id::integer);
	 END IF;
	 RETURN NEW;
	END; $gate$`, first, second))
	requireDataNoError(t, err)
	_, err = s.ExecContext(t.Context(), `CREATE TRIGGER account_repricing_test_gate BEFORE INSERT ON usage_repriced_costs
		FOR EACH ROW EXECUTE FUNCTION account_repricing_test_gate()`)
	requireDataNoError(t, err)
}
