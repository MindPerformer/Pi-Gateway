package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pi-gateway/internal/store"
)

type fixtureGeminiAccounts struct {
	account *store.Account
	enabled atomic.Bool
	pin     atomic.Int64
}

func (f *fixtureGeminiAccounts) Eligible(context.Context, *store.APIKey) ([]*store.Account, error) {
	if !f.enabled.Load() {
		return nil, nil
	}
	return []*store.Account{f.account}, nil
}
func (f *fixtureGeminiAccounts) Acquire(_ context.Context, _ *store.APIKey, _ string, pin int64) (*store.Account, func(), error) {
	f.pin.Store(pin)
	if !f.enabled.Load() || (pin != 0 && pin != f.account.ID) {
		return nil, nil, errors.New("fixture account unavailable")
	}
	return f.account, func() {}, nil
}
func (f *fixtureGeminiAccounts) Authorize(context.Context, *store.Account) (string, string, error) {
	return "fixture-token", "pi-gateway-fixture/1.0", nil
}

func TestGeminiResponsesRouteKeepsNativeThinkingAndNeverFallsBack(t *testing.T) {
	var chatCalls atomic.Int64
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		chatCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_native_fixture\",\"status\":\"completed\",\"output\":[]}}\n\n")
	}), "sse")
	turns := make(chan map[string]any, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-token" || r.Header.Get("User-Agent") != "pi-gateway-fixture/1.0" || r.Header.Get("ChatGPT-Account-Id") != "" {
			t.Error("provider credential or identity was not isolated")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		turns <- body
		w.Header().Set("Content-Type", "text/event-stream")
		encoded, _ := json.Marshal(body)
		if strings.Contains(string(encoded), "delayed event body") {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			time.Sleep(1100 * time.Millisecond)
		}
		events := []string{
			`{"event_type":"step.start","index":0,"step":{"type":"thought"}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"Checking."}}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"fixture-signature"}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"step.start","index":1,"step":{"type":"function_call","id":"call_lookup","name":"lookup"}}`,
			`{"event_type":"step.delta","index":1,"delta":{"type":"arguments_delta","arguments":"{\"id\":1}"}}`,
			`{"event_type":"step.stop","index":1}`,
			`{"event_type":"interaction.completed","interaction":{"id":"google_id","status":"requires_action","usage":{"total_input_tokens":10,"total_output_tokens":6,"total_cached_tokens":3,"total_thought_tokens":2,"total_tokens":18}}}`,
		}
		steps, _ := body["input"].([]any)
		if len(steps) > 1 {
			events = []string{
				`{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`,
				`{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"Found it."}}`,
				`{"event_type":"step.stop","index":0}`,
				`{"event_type":"interaction.completed","interaction":{"id":"google_id_2","status":"completed"}}`,
			}
		}
		if strings.Contains(string(encoded), "unsigned native fixture") && len(steps) == 1 {
			events = events[4:] // Google can omit a thought step for an actual tool call.
		}
		for _, event := range events {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
		}
	}))
	defer upstream.Close()
	accounts := &fixtureGeminiAccounts{account: &store.Account{ID: 53, Name: "Gemini fixture", AccountID: "fixture-subject", Enabled: true}}
	accounts.enabled.Store(true)
	h.baseConfig.Upstream.RequestTimeoutSeconds = 1
	h.dataPlane.providers = append(h.dataPlane.providers, &geminiBackend{accounts: accounts, client: func(string) (*http.Client, error) { return upstream.Client(), nil }, endpoint: upstream.URL})
	model := "gemini-4-neon"
	developer := map[string]any{"type": "message", "role": "developer", "content": "Remember this developer instruction."}
	user := map[string]any{"type": "message", "role": "user", "content": "Look this up"}
	status, payload := gatewayHTTP(t, h, map[string]any{
		"model": model, "input": []any{developer, user}, "instructions": "Only for the first turn.",
		"stream": false, "reasoning": map[string]any{"effort": "high"},
		"include": []string{"reasoning.encrypted_content"}, "store": true,
		"prompt_cache_key": "downstream-only", "client_metadata": map[string]any{"turn": "downstream-only"},
		"parallel_tool_calls": true, "tools": []any{map[string]any{
			"type": "function", "name": "lookup", "description": "lookup",
			"parameters": map[string]any{"type": "object"}, "strict": false,
		}},
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("initial response: %d %s", status, payload)
	}
	var first map[string]any
	if err := json.Unmarshal(payload, &first); err != nil {
		t.Fatal(err)
	}
	parent := stringField(first, "id")
	if !strings.HasPrefix(parent, geminiResponsePrefix) || strings.Contains(string(payload), "fixture-signature") || !strings.Contains(string(payload), "call_lookup") || !strings.Contains(string(payload), "Checking.") {
		t.Fatalf("bad translated response: %s", payload)
	}
	native := <-turns
	if native["model"] != model || native["store"] != false || native["stream"] != true {
		t.Fatalf("bad native request: %#v", native)
	}
	for k := range native {
		switch k {
		case "model", "store", "stream", "system_instruction", "tools", "generation_config", "input":
		default:
			t.Fatalf("non-Pi request field reached Gemini: %s", k)
		}
	}
	tool := native["tools"].([]any)[0].(map[string]any)
	if len(tool) != 4 || tool["type"] != "function" || tool["name"] != "lookup" || tool["description"] != "lookup" || tool["parameters"] == nil {
		t.Fatalf("non-Pi function declaration on the Gemini wire: %#v", tool)
	}
	generation := native["generation_config"].(map[string]any)
	if len(generation) != 2 || generation["thinking_level"] != "high" || generation["thinking_summaries"] != "auto" {
		t.Fatalf("unexpected Gemini generation config: %#v", generation)
	}
	found := map[string]any{"type": "function_call_output", "call_id": "call_lookup", "output": "lookup failed", "is_error": true}
	status, payload = gatewayHTTP(t, h, map[string]any{"model": model, "previous_response_id": parent, "input": []any{found}, "stream": false}, nil)
	if status != 200 || !strings.Contains(string(payload), "Found it.") {
		t.Fatalf("continued response: %d %s", status, payload)
	}
	native = <-turns
	asJSON, _ := json.Marshal(native)
	steps, ok := native["input"].([]any)
	if !ok || len(steps) < 2 {
		t.Fatalf("missing native tool transcript: %#v", native)
	}
	result, _ := steps[len(steps)-1].(map[string]any)
	if len(result) != 5 || result["type"] != "function_result" || result["name"] != "lookup" ||
		result["call_id"] != "call_lookup" || result["result"] != "lookup failed" || result["is_error"] != true {
		t.Fatalf("wrong Pi-style failed function_result on the upstream wire: %#v", result)
	}
	if native["system_instruction"] != "Remember this developer instruction." {
		t.Fatalf("Responses continuation lost role instructions or retained top-level instructions: %v", native["system_instruction"])
	}
	if i, j := strings.Index(string(asJSON), "fixture-signature"), strings.Index(string(asJSON), "function_result"); i < 0 || j <= i || accounts.pin.Load() != 53 || native["previous_response_id"] != nil {
		t.Fatalf("did not replay trusted signed Interactions steps in order: %s", asJSON)
	}
	if chatCalls.Load() != 0 {
		t.Fatal("Gemini invoked ChatGPT")
	}
	// Full-history clients send only the normal Responses output item IDs.
	initialInput := []any{developer, user}
	replayed := first["output"].([]any)
	for _, value := range replayed {
		item := value.(map[string]any)
		if item["type"] == "reasoning" {
			if item["encrypted_content"] == nil {
				t.Fatalf("Responses replay reference was not sent: %#v", item)
			}
			delete(item, "id")
		}
	}
	initialInput = append(initialInput, replayed...)
	initialInput = append(initialInput, found)
	status, payload = gatewayHTTP(t, h, map[string]any{"model": model, "input": initialInput, "stream": false}, nil)
	if status != 200 || !strings.Contains(string(payload), "Found it.") {
		t.Fatalf("full replay: %d %s", status, payload)
	}
	<-turns
	conn := dialGatewayContinuation(t, h, h.key)
	wsOut := gatewayExchange(t, conn, map[string]any{"type": "response.create", "model": model, "input": "WS using upstream SSE"})
	if id := gatewayResponseID(t, wsOut); !strings.HasPrefix(id, geminiResponsePrefix) {
		t.Fatalf("WS was not routed to Gemini: %#v", wsOut)
	}
	<-turns
	_ = conn.Close()
	req, _ := http.NewRequest(http.MethodGet, h.server.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+h.key)
	res, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(listed), `"id":"gemini-4-neon"`) || strings.Contains(string(listed), "gemini/gemini-4-neon") {
		t.Fatalf("expected a bare provider model: %d %s", res.StatusCode, listed)
	}
	status, payload = gatewayHTTP(t, h, map[string]any{"model": model, "input": "delayed event body", "stream": false}, nil)
	if status != 200 || !strings.Contains(string(payload), "call_lookup") {
		t.Fatalf("Gemini body incorrectly inherited header deadline: %d %s", status, payload)
	}
	<-turns
	status, payload = gatewayHTTP(t, h, map[string]any{"model": model, "input": "unsigned native fixture", "stream": false}, nil)
	if status != 200 || strings.Contains(string(payload), "skip_thought_signature_validator") {
		t.Fatalf("bad first unsigned response: %d %s", status, payload)
	}
	var unsigned map[string]any
	if err := json.Unmarshal(payload, &unsigned); err != nil {
		t.Fatal(err)
	}
	<-turns
	status, payload = gatewayHTTP(t, h, map[string]any{
		"model": model, "previous_response_id": unsigned["id"], "input": []any{found}, "stream": false,
	}, nil)
	if status != 200 || !strings.Contains(string(payload), "Found it.") {
		t.Fatalf("trusted unsigned tool continuation: %d %s", status, payload)
	}
	native = <-turns
	steps = native["input"].([]any)
	if len(steps) != 4 {
		t.Fatalf("unexpected unsigned native transcript: %#v", steps)
	}
	thought := steps[1].(map[string]any)
	call := steps[2].(map[string]any)
	if len(thought) != 2 || thought["type"] != "thought" || thought["signature"] != "skip_thought_signature_validator" ||
		call["type"] != "function_call" || call["id"] != "call_lookup" {
		t.Fatalf("missing scoped Pi-style unsigned call compatibility: %#v", steps)
	}
	accounts.enabled.Store(false)
	status, payload = gatewayHTTP(t, h, map[string]any{"model": model, "input": "test", "stream": false}, nil)
	if status != 503 || !strings.Contains(string(payload), "gemini_account_unavailable") || chatCalls.Load() != 0 {
		t.Fatalf("unavailable Gemini did not fail closed: %d %s", status, payload)
	}
	status, payload = gatewayHTTP(t, h, map[string]any{"model": "gpt-5.4", "input": "legacy", "stream": false}, nil)
	if status != 200 || chatCalls.Load() != 1 || !strings.Contains(string(payload), "resp_native_fixture") {
		t.Fatalf("legacy path changed: %d %s", status, payload)
	}
}

func TestGeminiSessionsRejectForeignState(t *testing.T) {
	var sessions geminiSessions
	step := map[string]any{"type": "thought", "signature": "native"}
	rec := geminiSession{keyID: 1, accountID: 2, subject: "grant-a", model: "gemini-4-neon", outputIDs: map[string]int{"rs_fixture": 0}}
	sessions.put("resp_pig_fixture", rec, []map[string]any{step})
	if _, ok := sessions.get("resp_pig_fixture", 2); ok {
		t.Fatal("foreign key obtained the native transcript")
	}
	items := []any{map[string]any{"type": "reasoning", "id": "rs_fixture"}}
	if replay, _, _ := sessions.replay(items, 2, "gemini-4-neon"); len(replay) != 0 {
		t.Fatal("foreign key obtained signed output")
	}
	if replay, _, _ := sessions.replay(items, 1, "gemini-4-carbon"); len(replay) != 0 {
		t.Fatal("cross-model replay accepted")
	}
	if replay, pin, identity := sessions.replay(items, 1, "gemini-4-neon"); replay["rs_fixture"]["signature"] != "native" || pin != 2 || identity != "grant-a" {
		t.Fatal("valid output did not resolve to the original state")
	}
}
