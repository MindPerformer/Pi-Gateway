package store

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func exerciseV9ProviderUpgrade(t *testing.T, st *Store) {
	t.Helper()
	ctx := context.Background()
	chat := &Account{Name: "Existing subscription", AccountID: "legacy-subject", Enabled: true, AccessToken: "legacy-access", RefreshToken: "legacy-refresh", OAuthClientID: "legacy-client", CodexRefreshToken: "optional-codex", Status: AccountStatusReady}
	if err := st.CreateAccount(ctx, chat); err != nil {
		t.Fatal(err)
	}
	group := policyGroup(t, st, "retained group", true, []int64{chat.ID}, "unrelated")
	key := policyKey(t, st, "retained key", group.ID)
	// Reconstruct v9's persisted state: notably the old credential row and its
	// group/key binding predate the discriminator, not a fixture pre-labelled chatgpt.
	for _, q := range []string{`DROP TABLE provider_account_credentials`, `DROP TABLE provider_oauth_settings`, `DROP TABLE provider_rules`, `DROP TABLE provider_rule_sets`, `ALTER TABLE accounts DROP COLUMN provider`, `ALTER TABLE captures DROP COLUMN provider`} {
		if _, e := st.ExecContext(ctx, q); e != nil {
			t.Fatal(e)
		}
	}
	if st.Driver() == "postgres" {
		if _, e := st.ExecContext(ctx, `UPDATE schema_migrations SET version=9`); e != nil {
			t.Fatal(e)
		}
	}
	if e := st.migrate(); e != nil {
		t.Fatal(e)
	}
	before, e := st.GetAccount(ctx, chat.ID)
	if e != nil || before == nil || before.Provider != ChatGPTProvider || before.AccessToken != "legacy-access" || before.RefreshToken != "legacy-refresh" || before.OAuthClientID != "legacy-client" || before.CodexRefreshToken != "optional-codex" || before.AccountID != "legacy-subject" || len(before.GroupIDs) != 1 || before.GroupIDs[0] != group.ID {
		t.Fatal("v9 ChatGPT data or scope did not survive migration")
	}
	secret := "private-fixture"
	if e = st.SetGeminiOAuthSettings(ctx, "our-client", "gateway", "1", &secret); e != nil {
		t.Fatal(e)
	}
	private := ProviderCredential{ClientID: "our-client", Access: "initial-access", Refresh: "initial-refresh", DPoPKey: "initial-key", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	a, e := st.CreateGeminiAccount(ctx, "Explicit Gemini", nil, []int64{group.ID}, private)
	if e != nil {
		t.Fatal(e)
	}
	if a.ID <= chat.ID || a.Provider != GeminiProvider || a.AccountID == "" || a.AccessToken != "" || a.RefreshToken != "" {
		t.Fatal("Gemini management projection crossed protocol boundary")
	}
	pool, e := st.EligibleAccountsForKey(ctx, key)
	if e != nil || len(pool) != 1 || pool[0].ID != chat.ID {
		t.Fatal("mixed legacy schedule")
	}
	google, e := st.EligibleProviderAccounts(ctx, GeminiProvider, "our-client", key)
	if e != nil || len(google) != 1 || google[0].ID != a.ID {
		t.Fatal("scoped Gemini grant missing")
	}
	old, e := st.GeminiCredential(ctx, a.ID)
	if e != nil {
		t.Fatal(e)
	}
	held, e := st.ClaimGeminiRefresh(ctx, a.ID, old.Revision, "owner", 1, 1000)
	if e != nil || !held {
		t.Fatal("cannot obtain lease")
	}
	if busy, e := st.ClaimGeminiRefresh(ctx, a.ID, old.Revision, "other", 100, 1100); e != nil || busy {
		t.Fatal("double refresh grant")
	}
	private.Access = "rotated-access"
	private.Refresh = "rotated-refresh"
	private.DPoPNonce = "bound-nonce"
	if e = st.FinishGeminiRefresh(ctx, a.ID, old.Revision, "owner", private); e != nil {
		t.Fatal(e)
	}
	rot, e := st.GeminiCredential(ctx, a.ID)
	if e != nil || rot.Access != private.Access || rot.Refresh != private.Refresh || rot.DPoPNonce != private.DPoPNonce || rot.Revision != old.Revision+1 || rot.GrantID != a.AccountID {
		t.Fatal("rotation failed")
	}
	if e = st.ReplaceGeminiGrant(ctx, a.ID, rot.Revision, private); e != nil {
		t.Fatal(e)
	}
	current, e := st.GetProviderAccount(ctx, GeminiProvider, a.ID)
	if e != nil || current == nil || current.AccountID == a.AccountID || current.Name != a.Name {
		t.Fatal("grant identity did not change on relink")
	}
	if e = st.migrate(); e != nil {
		t.Fatal(e)
	}
	if e = st.DeleteGeminiAccount(ctx, a.ID); e != nil {
		t.Fatal(e)
	}
	var remaining int
	if e = st.QueryRowContext(ctx, `SELECT COUNT(*) FROM provider_account_credentials`).Scan(&remaining); e != nil || remaining != 0 {
		t.Fatal("credential not deleted")
	}
	after, e := st.GetAccount(ctx, chat.ID)
	if e != nil || after == nil || after.CodexRefreshToken != before.CodexRefreshToken || after.RefreshToken != before.RefreshToken || after.GroupIDs[0] != group.ID {
		t.Fatal("legacy credential changed by provider operation")
	}
}
func TestProviderAccountsSQLiteV9Upgrade(t *testing.T) {
	exerciseV9ProviderUpgrade(t, openTestStore(t))
}
func TestProviderAccountsPostgresV9Upgrade(t *testing.T) {
	dsn := os.Getenv("PI_GATEWAY_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("PI_GATEWAY_TEST_POSTGRES_DSN is not set")
	}
	cfg, e := pgx.ParseConfig(dsn)
	if e != nil {
		t.Fatal("bad PostgreSQL fixture configuration")
	}
	admin := stdlib.OpenDB(*cfg)
	defer admin.Close()
	schema := "provider_test_" + strings.TrimPrefix(GenerateKey(), "sk-pi-")
	if _, e = admin.Exec("CREATE SCHEMA " + schema); e != nil {
		t.Fatal(e)
	}
	defer admin.Exec("DROP SCHEMA " + schema + " CASCADE")
	cfg.RuntimeParams["search_path"] = schema
	registered := stdlib.RegisterConnConfig(cfg)
	defer stdlib.UnregisterConnConfig(registered)
	st, e := OpenOptions(Options{Driver: "postgres", DSN: registered})
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	exerciseV9ProviderUpgrade(t, st)
}
