package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"pi-gateway/internal/rules"
	"pi-gateway/internal/store"
)

// Observe the actual two upstream sockets: recorder, directory and status
// assertions alone cannot prove that a request didn't leak to another provider.
func TestProviderRoutingIsExplicitAndPreservesChatGPT(t *testing.T) {
	const gem = "gemini-4-neon"
	var chatCalls, gemCalls atomic.Int32
	chats, gems := make(chan string, 12), make(chan string, 12)
	up := func(ch chan string, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		ch <- stringField(body, "model")
	}
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := chatCalls.Add(1)
		up(chats, r)
		if strings.HasSuffix(r.URL.Path, "/compact") {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"compact_native","object":"response.compaction","output":[{"type":"compaction","encrypted_content":"opaque"}]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_chat_%d\",\"status\":\"completed\",\"output\":[]}}\n\n", i)
	}), "sse")
	g := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gemCalls.Add(1)
		up(gems, r)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"google\",\"status\":\"completed\"}}\n\n")
	}))
	defer g.Close()
	f := &fixtureGeminiAccounts{account: &store.Account{ID: 87, AccountID: "test-google", Enabled: true}}
	if len(h.dataPlane.providers) != 1 || h.dataPlane.providers[0].providerID() != store.ChatGPTProvider {
		t.Fatal("ChatGPT must be a registered provider")
	}
	h.dataPlane.providers = append(h.dataPlane.providers, &geminiBackend{accounts: f, endpoint: g.URL, client: func(string) (*http.Client, error) { return g.Client(), nil }})
	request := func(name string) map[string]any {
		return map[string]any{"model": name, "stream": false, "input": "hello"}
	}
	check := func(name string, code int, bodyContains string) {
		t.Helper()
		status, body := gatewayHTTP(t, h, request(name))
		if status != code || !strings.Contains(string(body), bodyContains) {
			t.Fatalf("model %q => %d %s (wanted %d %q)", name, status, body, code, bodyContains)
		}
	}
	expectWire := func(ch chan string, want string) {
		t.Helper()
		select {
		case got := <-ch:
			if got != want {
				t.Fatalf("upstream model %q want %q", got, want)
			}
		default:
			t.Fatal("no request at intended upstream")
		}
	}

	// Existing installation has the dependency wired but no usable Gemini
	// account. An old opaque ChatGPT model works, even with an empty catalog.
	check("private-old-model", 200, "resp_chat_")
	expectWire(chats, "private-old-model")
	check(gem, 503, "gemini_account_unavailable")
	check("gemini-not-in-plan", 404, "model_not_found")
	f.enabled.Store(true)
	check("private-old-model", 404, "model_not_found")
	check("codex-mini-latest", 200, "resp_chat_")
	expectWire(chats, "codex-mini-latest")

	// A live catalog update gives an opaque ID an explicit owner. A later
	// conflicting name is neither implicitly routed nor advertised.
	seedModelCatalog(t, h, h.accountID, "private-old-model")
	check("private-old-model", 200, "resp_chat_")
	expectWire(chats, "private-old-model")
	check(gem, 200, geminiResponsePrefix)
	expectWire(gems, gem)
	seedModelCatalog(t, h, h.accountID, "private-old-model", gem)
	check(gem, 409, "ambiguous_model")
	status, raw := gatewayHTTP(t, h, request(gem), http.Header{"Authorization": {"Bearer invalid"}})
	if status != 401 || strings.Contains(string(raw), "ambiguous") {
		t.Fatalf("unauthenticated ownership oracle: %d %s", status, raw)
	}

	rt := h.dataPlane.settings.Get()
	rt.ModelMappings = map[string]string{"mine": "chatgpt:" + gem, "ultra": "gemini:" + gem, "plain": "private-old-model"}
	rt.CompactionMode = "off"
	if err := h.dataPlane.settings.Set(context.Background(), rt); err != nil {
		t.Fatal(err)
	}
	// Both public formats hide the collision and expose only bare aliases.
	expectModelIDs(t, h, h.key, "gemini-3.5-flash-lite", "gemini-4-carbon", "gemini-4-hydrogen", "mine", "plain", "private-old-model", "ultra")
	check("chatgpt:"+gem, 404, "model_not_found")
	check("gemini:"+gem, 404, "model_not_found")
	check("mine", 200, "resp_chat_")
	expectWire(chats, gem)
	check("ultra", 200, geminiResponsePrefix)
	expectWire(gems, gem)
	// Only admin mapping destinations may select a side. The public rule
	// context and incoming wire still use the alias; actual upstream IDs never do.
	conn := dialGatewayContinuation(t, h, h.key)
	defer conn.Close()
	msg := request("mine")
	msg["type"] = "response.create"
	if id := gatewayResponseID(t, gatewayExchange(t, conn, msg)); !strings.HasPrefix(id, "resp_chat_") {
		t.Fatalf("unexpected WS route: %s", id)
	}
	expectWire(chats, gem)
	resp, b := postCompactTest(t, h, "/backend-api/codex/responses/compact", `{"model":"mine","input":[]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("legacy alias compact => %d %s", resp.StatusCode, b)
	}
	expectWire(chats, gem)
	mismatch := request("mine")
	mismatch["previous_response_id"] = geminiResponsePrefix + "other"
	status, raw = gatewayHTTP(t, h, mismatch)
	if status != 400 || !strings.Contains(string(raw), "continuation_model_mismatch") {
		t.Fatalf("cross-provider parent: %d %s", status, raw)
	}
	if g, c := gemCalls.Load(), chatCalls.Load(); g != 2 || c != 6 {
		t.Fatalf("unexpected extra request: Gemini %d ChatGPT %d", g, c)
	}
}

// An explicitly selected native adapter still owns the turn after rules and
// compact shaping. A replacement model cannot redirect it across providers.
func TestProviderRoutingFencesNativeRulesAndSummary(t *testing.T) {
	var chatCalls atomic.Int32
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chatCalls.Add(1)
		http.Error(w, "unexpected generation", 502)
	}), "sse")
	f := &fixtureGeminiAccounts{account: &store.Account{ID: 44, AccountID: "native", Enabled: true}}
	f.enabled.Store(true)
	// No client is deliberately supplied: this test must never dial Gemini.
	h.dataPlane.providers = append(h.dataPlane.providers, &geminiBackend{accounts: f})
	rt := h.dataPlane.settings.Get()
	rt.CompactionMode = "on"
	rt.CompactionModel = "gemini-4-neon"
	if err := h.dataPlane.settings.Set(context.Background(), rt); err != nil {
		t.Fatal(err)
	}
	resp, b := postCompactTest(t, h, "/v1/responses/compact", `{"model":"gpt-5.5","input":[]}`)
	if resp.StatusCode != 400 || !strings.Contains(string(b), "provider_model_mismatch") {
		t.Fatalf("foreign summary model was not rejected locally: %d %s", resp.StatusCode, b)
	}
	publishUnifiedRules(t, h, unifiedRule("attempt-to-switch-provider", rules.PhaseRequest, 10, unifiedAction("model", "rewrite_model", map[string]any{"model": "gemini-4-neon"})))
	status, raw := gatewayHTTP(t, h, map[string]any{"model": "gpt-5.5", "input": "test", "stream": false})
	if status != 400 || !strings.Contains(string(raw), "provider_model_mismatch") || chatCalls.Load() != 0 {
		t.Fatalf("foreign rule model forwarded: %d %s chat=%d", status, raw, chatCalls.Load())
	}
}

// Existing unit-level protocol tests enter the native ChatGPT preparation step
// directly. Production code only reaches it through the registered adapter.
func (s *Server) prepare(ctx context.Context, r *http.Request, rawBody []byte, transport string) (*prepared, *apiError) {
	key, err := s.authenticate(ctx, r)
	if err != nil {
		return nil, unauthorizedResponses()
	}
	body, decodeErr := decodeClientBody(rawBody)
	if decodeErr != nil {
		return nil, decodeErr
	}
	return s.prepareChatGPT(ctx, r, providerRequest{key: key, body: body, raw: rawBody, settings: s.settings.Get()}, transport)
}
