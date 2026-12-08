package store

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestQuotaHistoryFollowsCredentialCASAndIdentity(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a := &Account{Name: "quota", Enabled: true, CodexAccessToken: "access", CodexRefreshToken: "refresh-1", CodexAccountID: "identity-1"}
	if err := st.CreateAccount(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	snapshot := func(at int64) string {
		b, _ := json.Marshal(map[string]any{"report": map[string]any{"fetched_at": at, "windows": []map[string]any{
			{"limit_id": "codex", "role": "secondary", "used_percent": 25, "reset_at": 800000000, "window_seconds": 604800},
		}}})
		return string(b)
	}
	if err := st.SaveAccountQuotaIfCurrent(t.Context(), a.ID, "refresh-1", snapshot(200000000), "plus", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveQuotaEstimate(t.Context(), &QuotaEstimate{AccountID: a.ID, LimitID: "codex", Role: "secondary", StartAt: 195200000, ResetAt: 800000000, AsOf: 200000000, UsedPercent: 25, TotalUSD: 1000, BaseTotalUSD: 600}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveAccountQuotaIfCurrent(t.Context(), a.ID, "stale-refresh", snapshot(200100000), "plus", ""); !errors.Is(err, ErrCodexCredentialChanged) {
		t.Fatalf("stale credential write = %v", err)
	}
	readings, err := st.QuotaReadings(t.Context(), a.ID, "codex", "secondary", 0, 900000000)
	if err != nil || len(readings) != 1 {
		t.Fatalf("CAS history = %+v, %v", readings, err)
	}
	if err := st.UpdateCodexCredentialsIfCurrent(t.Context(), a.ID, "refresh-1", "renewed", "refresh-2", 0, "identity-1"); err != nil {
		t.Fatal(err)
	}
	if estimate, err := st.GetQuotaEstimate(t.Context(), a.ID, "codex", "secondary"); err != nil || estimate == nil {
		t.Fatalf("ordinary renewal lost estimate = %+v, %v", estimate, err)
	}
	if err := st.UpdateCodexCredentialsIfCurrent(t.Context(), a.ID, "refresh-2", "other", "refresh-3", 0, "identity-2"); err != nil {
		t.Fatal(err)
	}
	readings, err = st.QuotaReadings(t.Context(), a.ID, "codex", "secondary", 0, 900000000)
	if err != nil || len(readings) != 0 {
		t.Fatalf("different identity inherited readings = %+v, %v", readings, err)
	}
	if estimate, err := st.GetQuotaEstimate(t.Context(), a.ID, "codex", "secondary"); err != nil || estimate != nil {
		t.Fatalf("different identity inherited estimate = %+v, %v", estimate, err)
	}
	if err := st.SaveQuotaEstimate(t.Context(), &QuotaEstimate{AccountID: a.ID, LimitID: "codex", Role: "secondary", AsOf: 200100000,
		TotalUSD: 1000, BaseTotalUSD: 600, ExpectedRefreshToken: "refresh-2"}); err != nil {
		t.Fatal(err)
	}
	if estimate, err := st.GetQuotaEstimate(t.Context(), a.ID, "codex", "secondary"); err != nil || estimate != nil {
		t.Fatalf("in-flight old view recreated a stale estimate = %+v, %v", estimate, err)
	}
	account, err := st.GetAccount(t.Context(), a.ID)
	if err != nil || account.QuotaJSON != "" {
		t.Fatalf("old quota remains after identity change: %+v, %v", account, err)
	}
}
