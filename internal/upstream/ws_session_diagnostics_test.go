package upstream

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
)

type sessionDiagnosticLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *sessionDiagnosticLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *sessionDiagnosticLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureSessionDiagnosticLogs(h *fallbackWireHarness) *sessionDiagnosticLog {
	output := &sessionDiagnosticLog{}
	logger := slog.New(slog.NewJSONHandler(output, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h.client.cfg.Logger, h.client.pool.logger = logger, logger
	return output
}

func sessionDiagnostics(t *testing.T, sink *fallbackWireSink) []map[string]any {
	t.Helper()
	var result []map[string]any
	for _, frame := range sink.frames {
		if frame.eventType != "ws_session" {
			continue
		}
		if frame.dir != "internal" || frame.kind != "transport" || frame.parsed {
			t.Fatalf("session diagnostic entered the wire event stream: %+v", frame)
		}
		var diagnostic map[string]any
		if err := json.Unmarshal(frame.raw, &diagnostic); err != nil {
			t.Fatalf("invalid diagnostic JSON: %v", err)
		}
		result = append(result, diagnostic)
	}
	return result
}

func sessionDiagnosticPhase(t *testing.T, values []map[string]any, phase string, attempt int) map[string]any {
	t.Helper()
	for _, value := range values {
		if value["phase"] == phase && value["attempt"] == float64(attempt) {
			return value
		}
	}
	t.Fatalf("missing diagnostic phase=%s attempt=%d: %+v", phase, attempt, values)
	return nil
}

func requireSessionDiagnostic(t *testing.T, got, want map[string]any) {
	t.Helper()
	for field, value := range want {
		if !reflect.DeepEqual(got[field], value) {
			t.Errorf("diagnostic %s=%v, want %v; full=%+v", field, got[field], value, got)
		}
	}
}

func TestWSSessionDiagnosticsSeparateConnectionReuseFromDelta(t *testing.T) {
	for _, change := range []string{"options", "history"} {
		t.Run(change, func(t *testing.T) { assertReusedFullSessionDiagnostic(t, change) })
	}
}

func assertReusedFullSessionDiagnostic(t *testing.T, change string) {
	t.Helper()
	h := newFallbackWireHarness(t, nil, nil)
	logs := captureSessionDiagnosticLogs(h)
	req := h.fullRequest()
	body := mustDecode(t, req.Body)
	reason := "options_mismatch"
	if change == "options" {
		body["instructions"] = "private-instructions-do-not-log"
	} else {
		body["input"] = []any{"private-history-do-not-log", "answer", "two"}
		reason = "input_prefix_mismatch"
	}
	req.Body = mustJSON(t, body)
	req.RequestID, req.SessionSource = "gateway-request-2", "session_id"
	req.ClientTransport, req.TransportSource = "http", "account"
	sink := &fallbackWireSink{}
	req.Sink = sink
	result, err := h.client.Stream(h.ctx, req, func(*Event) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	frame := h.nextFrame(t)
	if frame.connection != 1 || frame.body["previous_response_id"] != nil || !jsonEqual(frame.body["input"], body["input"]) {
		t.Fatalf("diagnostics changed reused full request: %+v", frame)
	}
	if result.Transport != "websocket" || req.Transport != "websocket-cached" {
		t.Fatalf("physical transport or configured mode changed: result=%+v mode=%s", result, req.Transport)
	}
	diagnostics := sessionDiagnostics(t, sink)
	prepared := sessionDiagnosticPhase(t, diagnostics, "prepared", 1)
	requireSessionDiagnostic(t, prepared, map[string]any{
		"requested_mode": "websocket-cached", "wire_transport": "websocket", "transport_source": "account",
		"connection_reused": true, "continuation_mode": "full", "reason": reason,
		"request_id": "gateway-request-2", "session_source": "session_id", "client_transport": "http",
	})
	sent := sessionDiagnosticPhase(t, diagnostics, "sent", 1)
	if sent["connection_id"] != prepared["connection_id"] || prepared["connection_id"] == "" {
		t.Fatal("prepared and sent diagnostics lost the actual connection identity")
	}
	assertSessionDiagnosticPrivacy(t, diagnostics, logs.text())
	if len(sink.usage) != 1 || len(sink.ids) != 1 {
		t.Fatalf("internal diagnostics affected usage or response IDs: usage=%v IDs=%v", sink.usage, sink.ids)
	}
	h.assertTraffic(t, 2, 1, 0)
}

func assertSessionDiagnosticPrivacy(t *testing.T, diagnostics []map[string]any, logs string) {
	t.Helper()
	data := string(mustJSON(t, diagnostics)) + logs
	for _, secret := range []string{"Bearer token-one", "wire-only", "fallback-wire", "private-instructions-do-not-log", "private-history-do-not-log", "private-upstream-message-do-not-log"} {
		if strings.Contains(data, secret) {
			t.Fatalf("diagnostic exposed private value %q", secret)
		}
	}
	if !strings.Contains(logs, "gateway-request-2") {
		t.Fatal("structured log cannot be correlated with the gateway request")
	}
}

func TestWSSessionDiagnosticsCorrelateFullFallback(t *testing.T) {
	h := newFallbackWireHarness(t, func(socket *websocket.Conn, create int64) bool {
		if create != 2 {
			return true
		}
		_ = socket.WriteJSON(map[string]any{"type": EventError, "error": map[string]any{
			"code": "previous_response_not_found", "message": "private-upstream-message-do-not-log",
		}})
		return false
	}, nil)
	logs := captureSessionDiagnosticLogs(h)
	req := h.fullRequest()
	req.RequestID = "gateway-request-2"
	sink := &fallbackWireSink{}
	req.Sink = sink
	var delivered []string
	if _, err := h.client.Stream(h.ctx, req, func(e *Event) error { delivered = append(delivered, e.Type); return nil }); err != nil {
		t.Fatal(err)
	}
	rejected, full := h.nextFrame(t), h.nextFrame(t)
	assertFallbackDelta(t, rejected, "r1", "two")
	if full.connection == rejected.connection || full.body["previous_response_id"] != nil {
		t.Fatal("full fallback did not replace the rejected connection")
	}
	diagnostics := sessionDiagnostics(t, sink)
	first := sessionDiagnosticPhase(t, diagnostics, "prepared", 1)
	second := sessionDiagnosticPhase(t, diagnostics, "prepared", 2)
	requireSessionDiagnostic(t, first, map[string]any{"connection_reused": true, "continuation_mode": "automatic_delta"})
	requireSessionDiagnostic(t, second, map[string]any{"connection_reused": false, "continuation_mode": "full", "request_id": "gateway-request-2"})
	if first["connection_id"] == second["connection_id"] || first["pool_key_fp"] != second["pool_key_fp"] {
		t.Fatal("fallback diagnostics lost same-lane/new-socket distinction")
	}
	assertSessionDiagnosticPrivacy(t, diagnostics, logs.text())
	if !strings.Contains(logs.text(), `"level":"WARN"`) || !strings.Contains(logs.text(), "previous_response_not_found") {
		t.Fatal("fallback has no correlated warning with its safe rejection code")
	}
	assertFallbackCompletedDelivery(t, req, delivered, sink)
	assertFallbackDiagnostics(t, sink)
	h.assertTraffic(t, 3, 2, 0)
}

func TestWSSessionDiagnosticsCorrelateHandshakeFallbackToSSE(t *testing.T) {
	h := newFallbackWireHarness(t, func(socket *websocket.Conn, create int64) bool {
		if create == 2 {
			return fallbackWireReject(socket)
		}
		return true
	}, func(w http.ResponseWriter, _ *http.Request, connection int64) bool {
		if connection == 2 {
			http.Error(w, "private-upstream-message-do-not-log", http.StatusBadGateway)
			return false
		}
		return true
	})
	logs := captureSessionDiagnosticLogs(h)
	req := h.fullRequest()
	req.RequestID = "gateway-request-2"
	sink := &fallbackWireSink{}
	req.Sink = sink
	result, err := h.client.Stream(h.ctx, req, func(*Event) error { return nil })
	if err != nil || result.Transport != "sse" || result.FallbackFrom != "websocket" {
		t.Fatalf("full request did not recover through HTTP: result=%+v err=%v", result, err)
	}
	diagnostics := sessionDiagnostics(t, sink)
	fallback := sessionDiagnosticPhase(t, diagnostics, "fallback_sse", 3)
	requireSessionDiagnostic(t, fallback, map[string]any{
		"requested_mode": "websocket-cached", "wire_transport": "sse", "connection_reused": false,
		"continuation_mode": "full", "request_id": "gateway-request-2", "connection_id": "",
	})
	assertSessionDiagnosticPrivacy(t, diagnostics, logs.text())
	if len(sink.usage) != 1 || !sink.usage[0].HasUsage {
		t.Fatalf("handshake diagnostic changed actual usage: %+v", sink.usage)
	}
	h.assertTraffic(t, 2, 2, 1)
}

func TestWSSessionDiagnosticsReportAmbiguousDisconnectWithoutReplay(t *testing.T) {
	h := newFallbackWireHarness(t, func(_ *websocket.Conn, create int64) bool { return create != 2 }, nil)
	logs := captureSessionDiagnosticLogs(h)
	req := h.fullRequest()
	req.RequestID = "gateway-request-2"
	sink := &fallbackWireSink{}
	req.Sink = sink
	if _, err := h.client.Stream(h.ctx, req, func(*Event) error { return nil }); err == nil {
		t.Fatal("ambiguous upstream disconnect unexpectedly succeeded")
	}
	diagnostics := sessionDiagnostics(t, sink)
	failure := sessionDiagnosticPhase(t, diagnostics, "read_failed", 1)
	requireSessionDiagnostic(t, failure, map[string]any{
		"requested_mode": "websocket-cached", "wire_transport": "websocket",
		"connection_reused": true, "continuation_mode": "automatic_delta", "request_id": "gateway-request-2",
	})
	for _, diagnostic := range diagnostics {
		if diagnostic["phase"] == "fallback_full" || diagnostic["phase"] == "fallback_sse" {
			t.Fatalf("ambiguous disconnect was labeled as a safe replay: %+v", diagnostic)
		}
	}
	assertSessionDiagnosticPrivacy(t, diagnostics, logs.text())
	if len(sink.usage) != 0 || !strings.Contains(logs.text(), `"level":"WARN"`) {
		t.Fatalf("disconnect lost warning or invented usage: usage=%+v log=%s", sink.usage, logs.text())
	}
	h.assertTraffic(t, 2, 1, 0)
}
