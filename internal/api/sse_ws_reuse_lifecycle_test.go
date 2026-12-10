package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"pi-gateway/internal/config"
	"pi-gateway/internal/store"
	"pi-gateway/internal/upstream"
)

type sseReuseHarness struct {
	*testHarness
	finished         chan struct{}
	terminalObserved chan error
	requestContext   chan context.Context
}

// This wrapper still flushes to a real HTTP client. Only the return from the
// successful terminal flush is held until that client closes its HTTP body,
// making the otherwise scheduling-dependent terminal/cancellation race exact.
type sseReuseTerminalGate struct {
	http.ResponseWriter
	ctx      context.Context
	observed chan error
	terminal bool
	waited   bool
}

func (w *sseReuseTerminalGate) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *sseReuseTerminalGate) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"type":"response.completed"`)) {
		w.terminal = true
	}
	return w.ResponseWriter.Write(p)
}

func (w *sseReuseTerminalGate) Flush() { _ = w.FlushError() }

func (w *sseReuseTerminalGate) FlushError() error {
	if err := http.NewResponseController(w.ResponseWriter).Flush(); err != nil {
		return err
	}
	if !w.terminal || w.waited {
		return nil
	}
	w.waited = true
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case <-w.ctx.Done():
		w.observed <- w.ctx.Err()
		return nil
	case <-timer.C:
		return fmt.Errorf("client did not close after receiving the terminal event")
	}
}

func newSSEReuseHarness(t *testing.T, backend *gatewayContinuationBackend, drain time.Duration, mode string) *sseReuseHarness {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "sse-reuse.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := newHarnessWithStore(t, backend, "websocket-cached", db, nil, func(cfg *config.Config, uc *upstream.Config) {
		cfg.Upstream.CancelDrainTimeoutSeconds = int(drain / time.Second)
		uc.CancelDrainTimeout = drain
	})
	observed := &sseReuseHarness{
		testHarness: h, finished: make(chan struct{}, 2),
		terminalObserved: make(chan error, 1), requestContext: make(chan context.Context, 2),
	}
	apiHandler := h.server.Config.Handler
	var requests atomic.Int64
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { observed.finished <- struct{}{} }()
		observed.requestContext <- r.Context()
		if requests.Add(1) == 1 {
			w = observed.wrapFirstWriter(w, r, mode)
		}
		apiHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	t.Cleanup(h.dataPlane.Close)
	h.server = front
	return observed
}

func (h *sseReuseHarness) wrapFirstWriter(w http.ResponseWriter, r *http.Request, mode string) http.ResponseWriter {
	switch mode {
	case "close_before_flush_returns":
		return &sseReuseTerminalGate{ResponseWriter: w, ctx: r.Context(), observed: h.terminalObserved}
	case "write_error", "flush_error":
		return &sseReuseTerminalFailure{ResponseWriter: w, phase: mode, observed: h.terminalObserved}
	default:
		return w
	}
}

func TestSSEUpstreamWebSocketReuseAfterTerminalClose(t *testing.T) {
	for _, drain := range []time.Duration{0, 180 * time.Second} {
		t.Run(fmt.Sprintf("drain=%s", drain), func(t *testing.T) {
			for _, mode := range []string{"read_to_eof", "close_after_terminal", "close_before_flush_returns"} {
				t.Run(mode, func(t *testing.T) { testSSEReuseAfterTerminalClose(t, drain, mode) })
			}
		})
	}
}

func testSSEReuseAfterTerminalClose(t *testing.T, drain time.Duration, mode string) {
	t.Helper()
	backend := newGatewayContinuationBackend()
	h := newSSEReuseHarness(t, backend, drain, mode)
	firstBody := sseReuseRequest([]any{gatewayUser("first")})
	if mode == "read_to_eof" {
		status, raw := gatewayHTTP(t, h.testHarness, firstBody)
		fallbackGatewaySuccess(t, fallbackGatewayHTTPReply(t, status, raw))
	} else {
		closeSSEReuseAfterCompleted(t, h, firstBody)
	}
	awaitSSEReuseHandler(t, h)
	if mode == "close_before_flush_returns" {
		select {
		case err := <-h.terminalObserved:
			if err != context.Canceled {
				t.Fatalf("expected actual HTTP request cancellation after terminal delivery: %v", err)
			}
		default:
			t.Fatal("terminal flush did not observe the client's HTTP close")
		}
	}
	first := gatewayObservedTurn(t, backend)
	secondBody := sseReuseRequest([]any{gatewayUser("first"), gatewayUser("second")})
	status, raw := gatewayHTTP(t, h.testHarness, secondBody)
	fallbackGatewaySuccess(t, fallbackGatewayHTTPReply(t, status, raw))
	awaitSSEReuseHandler(t, h)
	second := gatewayObservedTurn(t, backend)
	assertSSEReuseLifecycle(t, h.testHarness, backend, first, second)
}

func sseReuseRequest(input []any) map[string]any {
	body := gatewayCreate(input, "", "stable-sse-reuse-session")
	body["model"], body["stream"] = "gpt-6.1-sol", true
	return body
}

func closeSSEReuseAfterCompleted(t *testing.T, h *sseReuseHarness, body map[string]any) {
	t.Helper()
	response := postSSEReuse(t, h, body)
	defer response.Body.Close()
	scanner := bufio.NewScanner(response.Body)
	for {
		event, ok := readSSEReuseEvent(t, scanner)
		if !ok {
			break
		}
		if event["type"] == "response.completed" {
			gatewayResponseID(t, event)
			if err := response.Body.Close(); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("SSE ended before response.completed: %v", scanner.Err())
}

func postSSEReuse(t *testing.T, h *sseReuseHarness, body map[string]any) *http.Response {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.server.URL+"/v1/responses", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		t.Fatalf("SSE HTTP status=%d", response.StatusCode)
	}
	return response
}

func readSSEReuseEvent(t *testing.T, scanner *bufio.Scanner) (map[string]any, bool) {
	t.Helper()
	var data []string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" && len(data) > 0 {
			var event map[string]any
			if err := json.Unmarshal([]byte(strings.Join(data, "\n")), &event); err != nil {
				t.Fatalf("invalid SSE event: %v", err)
			}
			return event, true
		}
		if field, found := strings.CutPrefix(line, "data: "); found {
			data = append(data, field)
		}
	}
	return nil, false
}

func awaitSSEReuseHandler(t *testing.T, h *sseReuseHarness) {
	t.Helper()
	select {
	case <-h.finished:
	case <-time.After(5 * time.Second):
		t.Fatal("gateway did not finish the SSE turn")
	}
}

func assertSSEReuseLifecycle(t *testing.T, h *testHarness, backend *gatewayContinuationBackend, first, second gatewayTurn) {
	t.Helper()
	records, total, err := h.store.ListCaptures(t.Context(), store.CaptureFilter{Limit: 10, IncludePayloads: true})
	if err != nil || total != 2 || len(records) != 2 {
		t.Fatalf("capture count=%d/%d: %v", total, len(records), err)
	}
	firstRecord := sessionDiagnosticRecordFor(t, records, first.id)
	firstPrepared := sseReuseDiagnostic(t, firstRecord, "prepared")
	firstBaseline := sseReuseDiagnostic(t, firstRecord, "baseline")
	secondPrepared := sseReuseDiagnostic(t, sessionDiagnosticRecordFor(t, records, second.id), "prepared")
	t.Logf("connections=%d first_baseline=%s second_reused=%t second_reason=%s pool=%s/%s identity=%s/%s scope=%s/%s",
		backend.connections.Load(), firstBaseline.Reason, secondPrepared.ConnectionReused, secondPrepared.Reason,
		firstPrepared.PoolKeyFP, secondPrepared.PoolKeyFP, firstPrepared.IdentityFP, secondPrepared.IdentityFP,
		firstPrepared.SessionScopeFP, secondPrepared.SessionScopeFP)
	if firstPrepared.PoolKeyFP != secondPrepared.PoolKeyFP || firstPrepared.IdentityFP != secondPrepared.IdentityFP || firstPrepared.SessionScopeFP != secondPrepared.SessionScopeFP {
		t.Fatal("fixture unexpectedly changed session or account identity")
	}
	if backend.connections.Load() != 1 || first.connection != second.connection || !secondPrepared.ConnectionReused {
		t.Fatal("successful terminal delivery discarded the reusable upstream WebSocket")
	}
	if second.body["previous_response_id"] != first.id || !reflect.DeepEqual(second.body["input"], []any{gatewayUser("second")}) {
		t.Fatalf("reused WebSocket lost its automatic continuation: %v", second.body)
	}
	if secondPrepared.SessionSource != "prompt_cache_key" || secondPrepared.Reason != "matched" {
		t.Fatalf("unexpected continuation diagnostics: %+v", secondPrepared)
	}
}

func sseReuseDiagnostic(t *testing.T, record *store.Capture, phase string) recordedSessionDiagnostic {
	t.Helper()
	for _, frame := range captureFrames(record, "internal", "transport") {
		var diagnostic recordedSessionDiagnostic
		if err := json.Unmarshal(captureFrameBytes(t, frame), &diagnostic); err != nil {
			t.Fatal(err)
		}
		if diagnostic.Phase == phase {
			return diagnostic
		}
	}
	t.Fatalf("missing %s session diagnostic", phase)
	return recordedSessionDiagnostic{}
}

func TestDownstreamWebSocketKeepsUpstreamAfterTerminal(t *testing.T) {
	for _, drain := range []time.Duration{0, 180 * time.Second} {
		t.Run(fmt.Sprintf("drain=%s", drain), func(t *testing.T) {
			backend := newGatewayContinuationBackend()
			h := newSSEReuseHarness(t, backend, drain, "")
			conn := dialGatewayContinuation(t, h.testHarness, h.key)
			gatewayResponseID(t, gatewayExchange(t, conn, sseReuseRequest([]any{gatewayUser("first")})))
			first := gatewayObservedTurn(t, backend)
			gatewayResponseID(t, gatewayExchange(t, conn, sseReuseRequest([]any{gatewayUser("first"), gatewayUser("second")})))
			second := gatewayObservedTurn(t, backend)
			finishFallbackGateway(t, h.testHarness, 2)
			assertSSEReuseLifecycle(t, h.testHarness, backend, first, second)
		})
	}
}

// Expire the actual HTTP socket's write deadline exactly at terminal delivery.
// A large terminal reaches the socket from Write; a small terminal remains
// buffered until Flush. Both errors come from net/http, not a fake callback.
type sseReuseTerminalFailure struct {
	http.ResponseWriter
	phase    string
	observed chan error
	terminal bool
	reported bool
}

func (w *sseReuseTerminalFailure) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *sseReuseTerminalFailure) Write(p []byte) (int, error) {
	w.terminal = w.terminal || bytes.Contains(p, []byte(`"type":"response.completed"`))
	if w.terminal && w.phase == "write_error" {
		if err := http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
			w.observe(err)
			return 0, err
		}
	}
	n, err := w.ResponseWriter.Write(p)
	if w.terminal && w.phase == "write_error" {
		w.observe(err)
	}
	return n, err
}

func (w *sseReuseTerminalFailure) Flush() { _ = w.FlushError() }

func (w *sseReuseTerminalFailure) FlushError() error {
	if w.terminal && w.phase == "flush_error" {
		if err := http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
			w.observe(err)
			return err
		}
	}
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if w.terminal && w.phase == "flush_error" {
		w.observe(err)
	}
	return err
}

func (w *sseReuseTerminalFailure) observe(err error) {
	if err != nil && !w.reported {
		w.reported = true
		w.observed <- err
	}
}

func TestSSETerminalDeliveryFailureDiscardsUpstreamWebSocket(t *testing.T) {
	for _, drain := range []time.Duration{0, 180 * time.Second} {
		t.Run(fmt.Sprintf("drain=%s", drain), func(t *testing.T) {
			for _, phase := range []string{"write_error", "flush_error"} {
				t.Run(phase, func(t *testing.T) { testSSEReuseTerminalFailure(t, drain, phase) })
			}
		})
	}
}

func testSSEReuseTerminalFailure(t *testing.T, drain time.Duration, phase string) {
	t.Helper()
	backend := newGatewayContinuationBackend()
	if phase == "write_error" {
		backend.output = []any{map[string]any{"type": "message", "role": "assistant", "content": strings.Repeat("x", 16<<10)}}
	}
	h := newSSEReuseHarness(t, backend, drain, phase)
	response := postSSEReuse(t, h, sseReuseRequest([]any{gatewayUser("first")}))
	defer response.Body.Close()
	payload, readErr := io.ReadAll(response.Body)
	if readErr == nil || bytes.Contains(payload, []byte(`"type":"response.completed"`)) {
		t.Fatalf("failed terminal unexpectedly reached the client: read=%v payload=%q", readErr, payload)
	}
	awaitSSEReuseHandler(t, h)
	select {
	case err := <-h.terminalObserved:
		var timeout net.Error
		if !errors.As(err, &timeout) || !timeout.Timeout() {
			t.Fatalf("terminal %s did not fail on the actual HTTP socket: %v", phase, err)
		}
	default:
		t.Fatalf("terminal %s did not report a write deadline failure", phase)
	}
	assertSSEReuseAborted(t, h, true)
	first := gatewayObservedTurn(t, backend)
	assertSSEReuseNextStartsFresh(t, h, backend, first)
}

func TestSSECancellationBeforeTerminalDiscardsUpstreamWebSocket(t *testing.T) {
	for _, drain := range []time.Duration{0, 180 * time.Second} {
		t.Run(fmt.Sprintf("drain=%s", drain), func(t *testing.T) {
			testSSEReuseCanceledGeneration(t, drain)
		})
	}
}

func testSSEReuseCanceledGeneration(t *testing.T, drain time.Duration) {
	t.Helper()
	backend := newGatewayContinuationBackend()
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	backend.hook = func(socket *websocket.Conn, turn gatewayTurn) bool {
		if turn.id != "gateway-response-1" {
			return true
		}
		if err := socket.WriteJSON(map[string]any{"type": "response.output_text.delta", "response_id": turn.id, "delta": "partial"}); err != nil {
			return false
		}
		<-release
		return true
	}
	h := newSSEReuseHarness(t, backend, drain, "")
	response := postSSEReuse(t, h, sseReuseRequest([]any{gatewayUser("first")}))
	defer response.Body.Close()
	event, ok := readSSEReuseEvent(t, bufio.NewScanner(response.Body))
	if !ok || event["type"] != "response.output_text.delta" {
		t.Fatalf("expected partial output before canceling: %v", event)
	}
	requestContext := <-h.requestContext
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-requestContext.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("server did not observe the real client cancellation")
	}
	close(release)
	awaitSSEReuseHandler(t, h)
	assertSSEReuseAborted(t, h, drain > 0)
	first := gatewayObservedTurn(t, backend)
	assertSSEReuseNextStartsFresh(t, h, backend, first)
}

func assertSSEReuseAborted(t *testing.T, h *sseReuseHarness, reportedUsage bool) {
	t.Helper()
	if size := h.dataPlane.upstream.PoolSize(); size != 0 {
		t.Fatalf("unsuccessful terminal delivery kept %d pooled connections", size)
	}
	rows, total, err := h.store.ListUsageRecords(t.Context(), store.UsageFilter{Limit: 10})
	if err != nil || total != 1 || len(rows) != 1 {
		t.Fatalf("first-turn usage records: total=%d rows=%d err=%v", total, len(rows), err)
	}
	row := rows[0]
	if row.Outcome != "cancelled" || row.StatusCode != 499 {
		t.Fatalf("failed delivery became successful: outcome=%s status=%d", row.Outcome, row.StatusCode)
	}
	if reportedUsage && (row.TotalTokens == nil || *row.TotalTokens != 4) {
		t.Fatalf("actual upstream terminal usage was lost: %+v", row)
	}
}

func assertSSEReuseNextStartsFresh(t *testing.T, h *sseReuseHarness, backend *gatewayContinuationBackend, first gatewayTurn) {
	t.Helper()
	body := sseReuseRequest([]any{gatewayUser("first"), gatewayUser("second")})
	status, payload := gatewayHTTP(t, h.testHarness, body)
	fallbackGatewaySuccess(t, fallbackGatewayHTTPReply(t, status, payload))
	awaitSSEReuseHandler(t, h)
	second := gatewayObservedTurn(t, backend)
	if backend.connections.Load() != 2 || second.connection == first.connection {
		t.Fatal("failed delivery left the first upstream WebSocket reusable")
	}
	if second.body["previous_response_id"] != nil || !reflect.DeepEqual(second.body["input"], body["input"]) {
		t.Fatalf("next turn incorrectly continued the failed delivery: %v", second.body)
	}
	records, total, err := h.store.ListCaptures(t.Context(), store.CaptureFilter{Limit: 10, IncludePayloads: true})
	if err != nil || total != 2 || len(records) != 2 {
		t.Fatalf("capture count=%d/%d: %v", total, len(records), err)
	}
	prepared := sseReuseDiagnostic(t, sessionDiagnosticRecordFor(t, records, second.id), "prepared")
	if prepared.ConnectionReused || prepared.Reason != "no_entry" {
		t.Fatalf("failed delivery remained resumable: %+v", prepared)
	}
}
