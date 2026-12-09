package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pi-gateway/internal/store"
)

func TestProviderAccountManagementIsScopedAndSecretFree(t *testing.T) {
	st, e := store.Open(filepath.Join(t.TempDir(), "admin.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	s := managementServer(st)
	if e = s.BootstrapPassword(t.Context()); e != nil {
		t.Fatal(e)
	}
	mux := http.NewServeMux()
	s.Routes(mux, nil)
	managementHTTP(t, mux, "GET", "/api/providers/gemini/settings", "", "", 401)
	login := managementHTTP(t, mux, "POST", "/api/auth/login", "", `{"username":"admin","password":"test-password"}`, 200)
	var l struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(login.Body.Bytes(), &l)
	if l.Token == "" {
		t.Fatal("missing session")
	}
	call := func(method, path, body string, code int) string {
		t.Helper()
		w := managementHTTP(t, mux, method, path, l.Token, body, code)
		text := w.Body.String()
		for _, secret := range []string{"test-google-client-secret", "test-google-access", "test-google-refresh", "test-private-key", "test-chat-access"} {
			if strings.Contains(text, secret) {
				t.Fatal("private credential leaked through", path)
			}
		}
		return text
	}
	url := "/api/providers/gemini/settings"
	if got := call("GET", url, "", 200); !strings.Contains(got, `"configured":false`) {
		t.Fatal(got)
	}
	call("POST", "/api/providers/gemini/oauth/start", "{}", 409)
	call("PUT", url, `{"appName":"Pi","appVersion":"1","clientId":"owned"}`, 400)
	call("PUT", url, `{"appName":"OurGateway","appVersion":"1.1","clientId":"owned","clientSecret":"test-google-client-secret"}`, 200)
	if got := call("PUT", url, `{"appName":"OurGateway","appVersion":"1.2","clientId":"owned"}`, 200); !strings.Contains(got, `"clientSecretConfigured":true`) || !strings.Contains(got, "gemini-4-neon") {
		t.Fatal(got)
	}
	if got := call("POST", "/api/providers/gemini/oauth/start", `{"name":"desktop login"}`, 200); !strings.Contains(got, "accounts.google.com") || !strings.Contains(got, "127.0.0.1") {
		t.Fatal(got)
	}
	chat := &store.Account{Name: "Chat account", AccessToken: "test-chat-access", Enabled: true}
	if e = st.CreateAccount(t.Context(), chat); e != nil {
		t.Fatal(e)
	}
	g, e := st.CreateGeminiAccount(t.Context(), "Gemini account", nil, nil, store.ProviderCredential{ClientID: "owned", Access: "test-google-access", Refresh: "test-google-refresh", DPoPKey: "test-private-key", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()})
	if e != nil {
		t.Fatal(e)
	}
	list := func(path string) []map[string]any {
		var b struct {
			Accounts []map[string]any `json:"accounts"`
		}
		if err := json.Unmarshal([]byte(call("GET", path, "", 200)), &b); err != nil {
			t.Fatal(err)
		}
		return b.Accounts
	}
	if l := list("/api/accounts"); len(l) != 1 || l[0]["provider"] != "chatgpt" {
		t.Fatal("legacy list polluted")
	}
	if l := list("/api/accounts?provider=gemini"); len(l) != 1 || l[0]["authMode"] != "ai_ultra" || l[0]["provider"] != "gemini" || l[0]["has_chatgpt_credential"] != false {
		t.Fatal("Gemini list mislabeled")
	}
	if len(list("/api/accounts?provider=all")) != 2 {
		t.Fatal("combined membership list incomplete")
	}
	call("GET", "/api/accounts?provider=missing", "", 400)
	providerPath := fmt.Sprintf("/api/providers/gemini/accounts/%d", g.ID)
	call("PATCH", providerPath, `{"disabledModels":["gpt-fake"]}`, 400)
	call("PATCH", providerPath, `{"upstream_protocol":"ws"}`, 400)
	call("PATCH", providerPath, `{"name":"New Gemini","enabled":false,"disabledModels":["gemini-4-neon"]}`, 200)
	legacyPath := fmt.Sprintf("/api/accounts/%d", g.ID)
	call("DELETE", legacyPath, "", 404)
	call("POST", legacyPath+"/refresh", "{}", 404)
	call("POST", "/api/accounts/batch", fmt.Sprintf(`{"ids":[%d],"action":"enable"}`, g.ID), 200)
	if a, e := st.GetProviderAccount(t.Context(), store.GeminiProvider, g.ID); e != nil || a == nil || a.Enabled || a.Name != "New Gemini" {
		t.Fatal("cross-provider modification")
	}
	call("DELETE", fmt.Sprintf("/api/providers/gemini/accounts/%d", chat.ID), "", 404)
	call("DELETE", providerPath, "", 200)
	if len(list("/api/accounts?provider=gemini")) != 0 || len(list("/api/accounts")) != 1 {
		t.Fatal("wrong deletion scope")
	}
	call("PUT", url, `{"appName":"OurGateway","appVersion":"1","clientId":"new-owner"}`, 200)
	if got := call("GET", url, "", 200); !strings.Contains(got, `"clientSecretConfigured":false`) {
		t.Fatal("secret crossed client ID")
	}
}
