package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"pi-gateway/internal/piwire"
	"pi-gateway/internal/rules"
	"pi-gateway/internal/rulescapture"
	"pi-gateway/internal/store"
)

func TestRequestSessionSourceMatchesRoutingPriority(t *testing.T) {
	for _, tc := range []struct {
		name      string
		prompt    any
		headers   [][2]string
		websocket bool
		want      string
		value     string
	}{
		{"body before all headers", "body-session", [][2]string{{"session-id", "header-session"}, {"x-client-request-id", "request-one"}}, true, "prompt_cache_key", "body-session"},
		{"hyphen header before aliases", nil, [][2]string{{"session-id", "hyphen"}, {"session_id", "underscore"}, {"x-session-id", "x-session"}, {"x-client-request-id", "request-one"}}, true, "session-id", "hyphen"},
		{"underscore before trace", " ", [][2]string{{"session-id", " "}, {"session_id", "underscore"}, {"x-session-id", "x-session"}, {"x-client-request-id", "request-one"}}, false, "session_id", "underscore"},
		{"x-session before trace", nil, [][2]string{{"x-session-id", "x-session"}, {"x-client-request-id", "request-one"}}, false, "x-session-id", "x-session"},
		{"trace as last client hint", nil, [][2]string{{"x-client-request-id", "request-one"}}, true, "x-client-request-id", "request-one"},
		{"nonstring body ignored", true, [][2]string{{"session_id", "valid-header"}}, false, "session_id", "valid-header"},
		{"private websocket fallback", " ", [][2]string{{"session-id", "\t"}, {"x-client-request-id", " "}}, true, "downstream_websocket", "connection-private"},
		{"generated http fallback", nil, nil, false, "generated", "generated-value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			fallback := "generated-value"
			if tc.websocket {
				ctx = context.WithValue(ctx, downstreamWSContextKey{}, "connection-private")
				fallback = internalSessionID(ctx)
			}
			body := map[string]any{"prompt_cache_key": tc.prompt}
			headers := sessionDiagnosticHeaders(tc.headers...)
			if got := requestSessionSource(ctx, body, headers); got != tc.want {
				t.Fatalf("session source = %q, want %q", got, tc.want)
			}
			hints := []string{headers.Get("session-id"), headers.Get("session_id"), headers.Get("x-session-id"), headers.Get("x-client-request-id")}
			if got := piwire.DeriveSessionID(body, hints, func() string { return fallback }); got != tc.value {
				t.Fatalf("diagnostic source disagrees with routed identity: %q, want %q", got, tc.value)
			}
		})
	}
}

func sessionDiagnosticHeaders(fields ...[2]string) http.Header {
	headers := make(http.Header)
	for _, field := range fields {
		headers.Set(field[0], field[1])
	}
	return headers
}

func TestResolveTransportDecisionPreservesModeAndPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, global, key, account, client, mode, source string
	}{
		{"account ws", "sse", "websocket", "ws", "sse", "websocket-cached", "account"},
		{"account websocket alias", "sse", "auto", "websocket", "ws", "websocket-cached", "account"},
		{"account cached alias", "sse", "sse", "websocket-cached", "ws", "websocket-cached", "account"},
		{"account sse", "websocket-cached", "websocket-cached", " SSE ", "ws", "sse", "account"},
		{"key cached", "sse", "websocket-cached", "", "sse", "websocket-cached", "api_key"},
		{"key plain websocket", "websocket-cached", "websocket", "", "sse", "websocket", "api_key"},
		{"key passthrough websocket", "websocket-cached", "passthrough", "", "ws", "websocket", "api_key"},
		{"key passthrough http", "websocket-cached", "passthrough", "", "sse", "sse", "api_key"},
		{"global cached", "websocket-cached", "", "", "ws", "websocket-cached", "global"},
		{"global auto", "auto", "", "", "sse", "auto", "global"},
		{"global sse", "sse", "", "", "ws", "sse", "global"},
		{"global passthrough", "passthrough", "", "", "ws", "websocket", "global"},
		{"empty global", "", "", "", "sse", "sse", "global"},
		{"blank key falls through", "websocket-cached", " ", "", "sse", "websocket-cached", "global"},
		{"unknown account falls through", "sse", "websocket-cached", "unknown", "sse", "websocket-cached", "api_key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{}
			rt := &store.Settings{UpstreamTransport: tc.global}
			key := &store.APIKey{Transport: tc.key}
			account := &store.Account{UpstreamProtocol: tc.account}
			mode, source := s.resolveTransportDecision(rt, key, account, tc.client)
			if mode != tc.mode || source != tc.source {
				t.Fatalf("routing decision = %q/%q, want %q/%q", mode, source, tc.mode, tc.source)
			}
			if got := s.resolveTransport(rt, key, account, tc.client); got != tc.mode {
				t.Fatalf("diagnostics changed effective transport: %q, want %q", got, tc.mode)
			}
		})
	}
}

type sessionDiagnosticExpectation struct {
	ingress, configured, accountProtocol string
	transportSource, sessionSource       string
	clientTransport                      string
}

func TestGatewaySessionDiagnosticsStayOutOfResponsesAndBilling(t *testing.T) {
	for _, tc := range []sessionDiagnosticExpectation{
		{"http-sse", "websocket-cached", "", "global", "session_id", "sse"},
		{"websocket", "sse", "ws", "account", "downstream_websocket", "ws"},
	} {
		t.Run(tc.ingress, func(t *testing.T) {
			testGatewaySessionDiagnostics(t, tc)
		})
	}
}

func testGatewaySessionDiagnostics(t *testing.T, want sessionDiagnosticExpectation) {
	t.Helper()
	backend := newGatewayContinuationBackend()
	h := newHarness(t, backend, want.configured)
	t.Cleanup(h.dataPlane.Close)
	setSessionDiagnosticAccountProtocol(t, h, want.accountProtocol)
	publishUnifiedRules(t, h, unifiedRule("session-diagnostic-boundary", rules.PhaseResponseEvent, 10,
		unifiedSet("mark-event", "/session_test_marker", true)))
	exchange := newSessionDiagnosticExchange(t, h, want.ingress)
	input := []any{}
	var turns []gatewayTurn
	for _, prompt := range []string{"private-first-prompt", "private-next-prompt"} {
		input = append(input, gatewayUser(prompt))
		body := gatewayCreate(input, "", "")
		body["model"] = "gpt-5.5"
		reply := exchange(body)
		assertSessionDiagnosticReply(t, reply)
		turns = append(turns, gatewayObservedTurn(t, backend))
	}
	finishFallbackGateway(t, h, 2)
	assertSessionDiagnosticWire(t, backend, turns)
	assertSessionDiagnosticRecords(t, h, turns, want)
}

func setSessionDiagnosticAccountProtocol(t *testing.T, h *testHarness, protocol string) {
	t.Helper()
	if protocol == "" {
		return
	}
	account, err := h.store.GetAccount(t.Context(), h.accountID)
	if err != nil {
		t.Fatal(err)
	}
	account.UpstreamProtocol = protocol
	if err := h.store.UpdateAccount(t.Context(), account); err != nil {
		t.Fatal(err)
	}
	// The account override must win over a key that explicitly requests a fresh
	// WebSocket, as well as the global SSE default.
	key, err := h.store.GetKeyByValue(t.Context(), h.key)
	if err != nil {
		t.Fatal(err)
	}
	key.Transport = "websocket"
	if err := h.store.UpdateKey(t.Context(), key); err != nil {
		t.Fatal(err)
	}
}

func newSessionDiagnosticExchange(t *testing.T, h *testHarness, ingress string) func(map[string]any) fallbackGatewayReply {
	t.Helper()
	if ingress == "websocket" {
		conn := dialGatewayContinuation(t, h, h.key)
		return func(body map[string]any) fallbackGatewayReply {
			return fallbackGatewayWSReply(t, conn, body)
		}
	}
	request := 0
	return func(body map[string]any) fallbackGatewayReply {
		request++
		body["stream"] = true
		headers := sessionDiagnosticHeaders([2]string{"session_id", "diagnostic-private-session"}, [2]string{"x-client-request-id", fmt.Sprintf("diagnostic-private-request-%d", request)})
		status, payload := gatewayHTTP(t, h, body, headers)
		return fallbackGatewayHTTPReply(t, status, payload)
	}
}

func assertSessionDiagnosticReply(t *testing.T, reply fallbackGatewayReply) {
	t.Helper()
	fallbackGatewaySuccess(t, reply)
	for _, event := range reply.events {
		if event["session_test_marker"] != true {
			t.Fatalf("real event skipped response rules: %v", event)
		}
	}
}

func assertSessionDiagnosticWire(t *testing.T, backend *gatewayContinuationBackend, turns []gatewayTurn) {
	t.Helper()
	if backend.connections.Load() != 1 || backend.generations.Load() != 2 || backend.httpCalls.Load() != 0 {
		t.Fatalf("diagnostics changed socket reuse or request count: connections=%d generations=%d HTTP=%d", backend.connections.Load(), backend.generations.Load(), backend.httpCalls.Load())
	}
	if turns[0].body["previous_response_id"] != nil || turns[1].body["previous_response_id"] != turns[0].id || turns[0].connection != turns[1].connection {
		t.Fatalf("diagnostics changed continuation identity: first=%v second=%v", turns[0], turns[1])
	}
	if !reflect.DeepEqual(turns[1].body["input"], []any{gatewayUser("private-next-prompt")}) {
		t.Fatalf("second create did not send only the new input: %v", turns[1].body)
	}
}

type recordedSessionDiagnostic struct {
	RequestedMode    string `json:"requested_mode"`
	TransportSource  string `json:"transport_source"`
	WireTransport    string `json:"wire_transport"`
	Phase            string `json:"phase"`
	Attempt          int    `json:"attempt"`
	ConnectionReused bool   `json:"connection_reused"`
	ContinuationMode string `json:"continuation_mode"`
	Reason           string `json:"reason"`
	RequestID        string `json:"request_id"`
	AccountID        int64  `json:"account_id"`
	ClientKeyID      int64  `json:"client_key_id"`
	SessionSource    string `json:"session_source"`
	ClientTransport  string `json:"client_transport"`
	SessionScopeFP   string `json:"session_scope_fp"`
	IdentityFP       string `json:"identity_fp"`
	PoolKeyFP        string `json:"pool_key_fp"`
	ConnectionID     string `json:"connection_id"`
	PoolScopeSource  string `json:"pool_scope_source"`
}

func assertSessionDiagnosticRecords(t *testing.T, h *testHarness, turns []gatewayTurn, want sessionDiagnosticExpectation) {
	t.Helper()
	records, total, err := h.store.ListCaptures(t.Context(), store.CaptureFilter{Limit: 10, IncludePayloads: true})
	if err != nil || total != 2 || len(records) != 2 {
		t.Fatalf("capture count = %d/%d, want two: %v", total, len(records), err)
	}
	rows := fallbackGatewayUsageRows(t, h, 2)
	// These turns are strictly sequential; the independent ledger ID order
	// lets us verify correlation without trusting the diagnostic request ID.
	if rows[0].ID > rows[1].ID {
		rows[0], rows[1] = rows[1], rows[0]
	}
	var observed []recordedSessionDiagnostic
	var cost int64
	for index, turn := range turns {
		record := sessionDiagnosticRecordFor(t, records, turn.id)
		row := rows[index]
		assertSessionDiagnosticEventBoundary(t, record, row, want)
		diagnostic := sessionDiagnosticPrepared(t, record)
		assertSessionDiagnosticAttribution(t, diagnostic, row, want, index)
		observed = append(observed, diagnostic)
		cost += *row.CostMicros
	}
	assertSessionDiagnosticSharedConnection(t, observed[0], observed[1])
	assertFallbackGatewayCharges(t, h, 2, cost)
}

func sessionDiagnosticRecordFor(t *testing.T, records []*store.Capture, responseID string) *store.Capture {
	t.Helper()
	for _, record := range records {
		if record.ResponseID == responseID {
			return record
		}
	}
	t.Fatalf("missing capture for %s", responseID)
	return nil
}

func assertSessionDiagnosticEventBoundary(t *testing.T, record *store.Capture, row store.UsageRecord, want sessionDiagnosticExpectation) {
	t.Helper()
	if record.UpstreamTransport != "websocket" || record.ClientTransport != want.clientTransport || record.Outcome != store.OutcomeOK {
		t.Fatalf("capture wire protocol/outcome changed: %+v", record)
	}
	if record.PromptTokens != 3 || record.CompletionTokens != 1 || record.TotalTokens != 4 {
		t.Fatalf("diagnostics changed captured usage: %d/%d/%d", record.PromptTokens, record.CompletionTokens, record.TotalTokens)
	}
	if len(rulescapture.EventFrames(record)) != 2 || len(unifiedTraces(t, record, "session-diagnostic-boundary")) != 2 {
		t.Fatal("internal diagnostic entered the response rule event stream")
	}
	if len(captureFrames(record, "in", store.KindWSFrame)) != 2 || len(captureFrames(record, "out", store.KindWSFrame)) != 1 {
		t.Fatal("internal diagnostic changed recorded upstream protocol frames")
	}
	assertSessionDiagnosticUsage(t, row, want.clientTransport)
}

func assertSessionDiagnosticUsage(t *testing.T, row store.UsageRecord, clientTransport string) {
	t.Helper()
	if row.Outcome != "succeeded" || row.UpstreamTransport != "websocket" || row.ClientTransport != clientTransport {
		t.Fatalf("diagnostics changed ledger outcome/protocol: %+v", row)
	}
	if row.InputTokens == nil || row.OutputTokens == nil || row.TotalTokens == nil || row.CostMicros == nil {
		t.Fatalf("diagnostics lost terminal usage: %+v", row)
	}
	if *row.InputTokens != 3 || *row.OutputTokens != 1 || *row.TotalTokens != 4 || *row.CostMicros <= 0 {
		t.Fatalf("diagnostics changed terminal usage or pricing: %+v", row)
	}
}

func sessionDiagnosticPrepared(t *testing.T, record *store.Capture) recordedSessionDiagnostic {
	t.Helper()
	var prepared recordedSessionDiagnostic
	phases := make(map[string]int)
	for _, frame := range captureFrames(record, "internal", "transport") {
		if frame.Type != "ws_session" {
			t.Fatalf("unexpected internal transport diagnostic: %s", frame.Type)
		}
		raw := captureFrameBytes(t, frame)
		assertSessionDiagnosticPrivacy(t, raw, frame)
		var diagnostic recordedSessionDiagnostic
		if err := json.Unmarshal(raw, &diagnostic); err != nil {
			t.Fatal(err)
		}
		phases[diagnostic.Phase]++
		if diagnostic.Phase == "prepared" {
			prepared = diagnostic
		}
	}
	if phases["prepared"] != 1 || phases["sent"] != 1 || phases["baseline"] != 1 {
		t.Fatalf("missing or duplicated session lifecycle diagnostics: %v", phases)
	}
	return prepared
}

func assertSessionDiagnosticPrivacy(t *testing.T, raw []byte, frame store.Frame) {
	t.Helper()
	if frame.RuleEventID != "" {
		t.Fatal("internal transport diagnostic acquired a response rule event ID")
	}
	for _, private := range []string{"private-first-prompt", "private-next-prompt", "diagnostic-private-session", "diagnostic-private-request-", "sk-pi-test", "refresh-token"} {
		if bytes.Contains(raw, []byte(private)) {
			t.Fatalf("diagnostic contains a raw private value %q", private)
		}
	}
}

func assertSessionDiagnosticAttribution(t *testing.T, diagnostic recordedSessionDiagnostic, row store.UsageRecord, want sessionDiagnosticExpectation, index int) {
	t.Helper()
	if diagnostic.RequestedMode != "websocket-cached" || diagnostic.TransportSource != want.transportSource || diagnostic.WireTransport != "websocket" {
		t.Fatalf("configured mode/source was confused with actual wire transport: %+v", diagnostic)
	}
	if diagnostic.SessionSource != want.sessionSource || diagnostic.ClientTransport != want.clientTransport || diagnostic.PoolScopeSource != "request_scope" {
		t.Fatalf("session source changed: %+v", diagnostic)
	}
	if diagnostic.RequestID != row.RequestID || diagnostic.AccountID != row.AccountID || diagnostic.ClientKeyID != row.APIKeyID || diagnostic.Attempt != 1 {
		t.Fatalf("diagnostic does not identify its single logical request: %+v, ledger=%+v", diagnostic, row)
	}
	mode, reason := "full", "no_entry"
	if index > 0 {
		mode, reason = "automatic_delta", "matched"
	}
	if diagnostic.ConnectionReused != (index > 0) || diagnostic.ContinuationMode != mode || diagnostic.Reason != reason {
		t.Fatalf("diagnostic disagrees with observed fresh/delta wire behavior: %+v", diagnostic)
	}
}

func assertSessionDiagnosticSharedConnection(t *testing.T, first, second recordedSessionDiagnostic) {
	t.Helper()
	if first.RequestID == "" || first.RequestID == second.RequestID {
		t.Fatal("two logical requests did not have distinct diagnostic request IDs")
	}
	for name, pair := range map[string][2]string{
		"connection": {first.ConnectionID, second.ConnectionID},
		"session":    {first.SessionScopeFP, second.SessionScopeFP},
		"identity":   {first.IdentityFP, second.IdentityFP},
		"pool":       {first.PoolKeyFP, second.PoolKeyFP},
	} {
		if pair[0] == "" || pair[0] != pair[1] {
			t.Errorf("same live conversation has inconsistent %s diagnostic: %v", name, pair)
		}
	}
}
