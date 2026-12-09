package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestChatGPTModelIDsIncludeDisabledButExcludeGemini(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "gateway.db"))
	requireDataNoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	chat := &Account{Name: "Disabled ChatGPT", SupplementalModels: []string{"legacy-custom"}}
	requireDataNoError(t, s.CreateAccount(ctx, chat))
	requireDataNoError(t, s.SaveAccountModelCatalog(ctx, chat.ID, &ModelCatalog{
		Models: []CatalogModel{{ID: "native-chat-model"}}, FetchedAt: 123, AttemptedAt: 123,
	}))
	secret := "fixture-secret"
	requireDataNoError(t, s.SetGeminiOAuthSettings(ctx, "our-client", "fixture-gateway", "1.0", &secret))
	google, err := s.CreateGeminiAccount(ctx, "Google fixture", nil, nil, ProviderCredential{
		ClientID: "our-client", Access: "fixture-access", Refresh: "fixture-refresh", DPoPKey: "fixture-key",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	})
	requireDataNoError(t, err)
	_, err = s.ExecContext(ctx, `UPDATE accounts SET supplemental_models=? WHERE id=?`, `["gemini-only-model"]`, google.ID)
	requireDataNoError(t, err)

	got, err := s.ChatGPTModelIDs(ctx)
	requireDataNoError(t, err)
	if want := map[string]bool{"legacy-custom": true, "native-chat-model": true}; !reflect.DeepEqual(got, want) {
		t.Fatalf("catalog ownership = %#v, want %#v", got, want)
	}
}
