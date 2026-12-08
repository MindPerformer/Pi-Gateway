package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"pi-gateway/internal/piwire"
	"pi-gateway/internal/rules"
	"pi-gateway/internal/upstream"
)

func TestSIWCHeadersApplyToActualHandshakeAndPersistedRules(t *testing.T) {
	const accessToken = "primary-siwc-token"
	for _, tc := range []struct {
		name, accountID string
		siwc            bool
	}{
		{"SIWC", "chatgpt:user@example.com", true},
		{"other identity", "upstream-account", false},
	} {
		for _, mode := range []string{"direct", "default profile", "persisted legacy rule"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				seen := make(chan http.Header, 1)
				h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !websocket.IsWebSocketUpgrade(r) {
						http.Error(w, "test requires an actual WebSocket handshake", http.StatusInternalServerError)
						return
					}
					seen <- r.Header.Clone()
					socket, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
					if err != nil {
						t.Errorf("upgrade upstream socket: %v", err)
						return
					}
					defer socket.Close()
					if _, _, err := socket.ReadMessage(); err != nil {
						t.Errorf("read response.create: %v", err)
						return
					}
					if err := socket.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-header","status":"completed","output":[]}}`)); err != nil {
						t.Errorf("complete upstream response: %v", err)
					}
				}), "websocket")
				t.Cleanup(h.dataPlane.Close)
				account, err := h.store.GetAccount(t.Context(), h.accountID)
				if err != nil {
					t.Fatal(err)
				}
				account.AccountID, account.AccessToken = tc.accountID, accessToken
				if err := h.store.UpdateAccount(t.Context(), account); err != nil {
					t.Fatal(err)
				}
				if mode == "persisted legacy rule" {
					// Publish through storage so an already saved header rule is applied
					// alongside the embedded profile, rather than injecting a mock engine.
					publishUnifiedRules(t, h, unifiedRule("legacy-local-account-header", rules.PhaseUpstreamHeaders, 10,
						unifiedSet("account", "/chatgpt-account-id", []any{"legacy-workspace"}),
						unifiedSet("beta", "/openai-beta", []any{"legacy-beta"}),
						unifiedSet("originator", "/originator", []any{"legacy-originator"}),
						unifiedSet("marker", "/x-header-rule-marker", []any{"persisted"})))
				}
				r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				r.Header.Set("Authorization", "Bearer "+h.key)
				r.Header.Set("session_id", "header-test-session")
				p, apiErr := h.dataPlane.prepare(t.Context(), r, []byte(`{"model":"test","input":[]}`), "sse")
				if apiErr != nil {
					t.Fatal(apiErr)
				}
				defer p.Release()
				if mode == "direct" {
					p.RuleEngine = nil
				} else if p.RuleEngine == nil {
					t.Fatal("test did not load the header rule engine")
				}
				req, err := h.dataPlane.newUpstreamRequest(t.Context(), p)
				if err != nil {
					t.Fatal(err)
				}
				checkHeaders := func(transport string, headers http.Header) {
					t.Helper()
					wantAccount, wantBeta, wantOriginator := "", "", ""
					if !tc.siwc {
						if mode == "persisted legacy rule" {
							wantAccount, wantBeta, wantOriginator = "legacy-workspace", "legacy-beta", "legacy-originator"
						} else if transport == "websocket" {
							wantAccount, wantBeta, wantOriginator = tc.accountID, piwire.BetaWebSocket, "pi"
						}
					}
					for name, want := range map[string]string{"chatgpt-account-id": wantAccount, "OpenAI-Beta": wantBeta, "originator": wantOriginator} {
						if got := headers.Get(name); got != want {
							t.Errorf("%s %s = %q, want %q", transport, name, got, want)
						}
						if want == "" {
							if _, present := headers[http.CanonicalHeaderKey(name)]; present {
								t.Errorf("%s retained an empty %s header", transport, name)
							}
						}
					}
					if headers.Get("Authorization") != "Bearer "+accessToken {
						t.Errorf("%s changed the SIWC credential", transport)
					}
					if headers.Get("User-Agent") == "" || headers.Get("X-Client-Request-Id") != "header-test-session" {
						t.Errorf("%s lost client or session metadata", transport)
					}
					if mode == "persisted legacy rule" && headers.Get("X-Header-Rule-Marker") != "persisted" {
						t.Errorf("%s did not apply the saved header rule", transport)
					}
				}
				checkHeaders("sse", req.SSEHeaders)
				checkHeaders("websocket", req.WSHeaders)
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				result, err := h.dataPlane.upstream.Stream(ctx, req, func(*upstream.Event) error { return nil })
				if err != nil || result == nil || result.Transport != "websocket" {
					t.Fatalf("actual WebSocket exchange: result=%+v error=%v", result, err)
				}
				select {
				case headers := <-seen:
					checkHeaders("websocket", headers)
				case <-ctx.Done():
					t.Fatal("upstream handler did not receive the WebSocket handshake")
				}
				stored, err := h.store.GetAccount(t.Context(), h.accountID)
				if err != nil {
					t.Fatal(err)
				}
				if p.Account.AccountID != tc.accountID || stored.AccountID != tc.accountID || stored.AccessToken != accessToken {
					t.Fatal("header construction changed the account identity or credential")
				}
			})
		}
	}
}
