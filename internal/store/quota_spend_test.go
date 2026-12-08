package store

import (
	"encoding/json"
	"testing"
	"time"
)

func quotaSnapshotForTest(t *testing.T, at, reset int64, used float64, reportError string) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"report": map[string]any{
		"fetched_at": at, "error": reportError,
		"windows": []map[string]any{{"limit_id": "codex", "role": "secondary", "used_percent": used, "reset_at": reset, "window_seconds": 604800}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestQuotaReadingsPersistAndKeepOnlyFreshSuccessfulSnapshots(t *testing.T) {
	db := openTestStore(t)
	const start int64 = 1_800_000_000_000
	const reset = start + 604800000
	for _, sample := range []struct {
		at   int64
		used float64
		err  string
	}{
		{start, 20, ""},
		{start, 20, ""},
		{start - 1, 10, ""},
		{start + 1000, 20, ""},
		{start + 2000, 25, ""},
		{start + 3000, 30, "failed"},
		{start + int64(5*time.Minute/time.Millisecond) + 2000, 25, ""},
	} {
		if err := db.RecordQuotaSnapshotJSON(t.Context(), 1, quotaSnapshotForTest(t, sample.at, reset, sample.used, sample.err)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := db.QuotaReadings(t.Context(), 1, "codex", "secondary", 0, reset)
	if err != nil || len(got) != 3 || got[0].At != start || got[1].UsedPercent != 25 || got[2].At != start+302000 {
		t.Fatalf("persisted readings = %+v, %v", got, err)
	}
	other, err := db.QuotaReadings(t.Context(), 2, "codex", "secondary", 0, reset)
	if err != nil || len(other) != 0 {
		t.Fatalf("another account's readings = %+v, %v", other, err)
	}
}

func TestQuotaReadingsRetentionAndTransactionOwnership(t *testing.T) {
	db := openTestStore(t)
	const start int64 = 1_800_000_000_000
	const later = start + int64(46*24*time.Hour/time.Millisecond)
	if err := db.RecordQuotaSnapshotJSON(t.Context(), 1, quotaSnapshotForTest(t, start, start+604800000, 20, "")); err != nil {
		t.Fatal(err)
	}
	// The transaction helper must leave the enclosing quota CAS in charge of
	// committing. An abandoned enclosing transaction cannot publish readings.
	_, err := withStoreTransaction(db, t.Context(), nil, func(tx *storeTx) (struct{}, error) {
		return struct{}{}, tx.recordQuotaSnapshotJSON(t.Context(), 1, quotaSnapshotForTest(t, later, later+604800000, 30, ""))
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.QuotaReadings(t.Context(), 1, "codex", "secondary", 0, later+1)
	if err != nil || len(got) != 1 || got[0].At != start {
		t.Fatalf("uncommitted readings escaped: %+v, %v", got, err)
	}
	if err := db.RecordQuotaSnapshotJSON(t.Context(), 1, quotaSnapshotForTest(t, later, later+604800000, 30, "")); err != nil {
		t.Fatal(err)
	}
	got, err = db.QuotaReadings(t.Context(), 1, "codex", "secondary", 0, later+1)
	if err != nil || len(got) != 1 || got[0].At != later {
		t.Fatalf("retained readings = %+v, %v", got, err)
	}
}
