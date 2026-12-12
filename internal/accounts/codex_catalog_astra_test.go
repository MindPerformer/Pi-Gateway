package accounts

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"pi-gateway/internal/config"
	"pi-gateway/internal/store"
)

// A mock upstream applies the officially documented client-version floor.
// It does not claim to observe a live account's entitlement.
func TestCodexCatalogAstraWithReleaseLookupUnavailable(t *testing.T) {
	const model = "gpt-6.3-astra"
	for _, tc := range []struct {
		name, configured, release, version string
		visible                            bool
	}{
		{"offline automatic fallback", "auto", "", "0.177.1", true},
		{"online latest stable", "auto", "0.177.3", "0.177.3", true},
		{"explicit older version is respected", "0.160.0", "", "0.160.0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := newAccountsTestStore(t)
			expires := time.Now().Add(time.Hour).UnixMilli()
			a := &store.Account{Name: "astra model catalog", AccountID: "fixture-primary-id", AccessToken: "fixture-primary", ExpiresAt: expires}
			if err := db.CreateAccount(ctx, a); err != nil {
				t.Fatal(err)
			}
			if err := db.SaveCodexCredential(ctx, a.ID, "fixture-codex", "fixture-refresh", "", expires, "fixture-codex-id"); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			manager, _ := newCodexVersionTestManager(t, "", func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.String() == codexLatestReleaseURL:
					calls.Add(1)
					if r.Header.Get("Authorization") != "" {
						t.Error("release lookup received credentials")
					}
					if tc.release != "" {
						return codexVersionTestRelease(tc.release), nil
					}
					return codexVersionTestResponse(503, "unavailable"), nil
				case r.URL.Path == "/backend-api/codex/models":
					v := r.URL.Query().Get("client_version")
					if v != tc.version || r.Header.Get("Version") != v || r.Header.Get("Authorization") != "Bearer fixture-codex" {
						t.Errorf("catalog request version=%q, version header=%q", v, r.Header.Get("Version"))
					}
					if compareCodexVersions(v, "0.177.1") < 0 {
						return codexVersionTestResponse(200, `{"models":[]}`), nil
					}
					return codexVersionTestResponse(200, `{"models":[{"slug":"gpt-6.3-astra","display_name":"GPT-6.3 Astra","visibility":"list","supported_in_api":true,"input_modalities":["text","image","audio"]}]}`), nil
				case r.URL.Path == "/v1/models":
					return codexVersionTestResponse(200, `{"models":[]}`), nil
				default:
					return nil, fmt.Errorf("unexpected synthetic request path %s", r.URL.Path)
				}
			})
			manager = New(db, nil, manager.factory, Options{Logger: manager.logger})
			cfg := config.Default()
			cfg.Models.CodexClientVersion = tc.configured
			result, err := manager.RefreshModelCatalog(ctx, a, cfg, "")
			if err != nil || result == nil || result.Error != "" {
				t.Fatalf("refresh: %+v %v", result, err)
			}
			saved, err := db.GetAccountModelCatalog(ctx, a.ID)
			if err != nil || saved == nil {
				t.Fatalf("read: %v", err)
			}
			got := saved.SourceCatalogs[store.ModelSourceCodex].Models
			if (len(got) == 1) != tc.visible || len(got) > 1 {
				t.Fatalf("expected model visibility %v, got %v", tc.visible, got)
			}
			if tc.visible && (got[0].ID != model || string(got[0].Metadata["input_modalities"]) != `["text","image","audio"]`) {
				t.Fatalf("native entry metadata changed: %+v", got[0])
			}
			wantCalls := int32(1)
			if tc.configured != "auto" {
				wantCalls = 0
			}
			if calls.Load() != wantCalls {
				t.Fatalf("release calls=%d want %d", calls.Load(), wantCalls)
			}
		})
	}
}
