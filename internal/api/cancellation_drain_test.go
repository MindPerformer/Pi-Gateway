package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"pi-gateway/internal/config"
	"pi-gateway/internal/store"
	"pi-gateway/internal/upstream"
)

const cancellationDrainRequest = `{"model":"gpt-6.1-sol","stream":true,"input":[{"role":"user","content":"test"}]}`
const cancellationDrainTerminal = `{"type":"response.completed","response":{"id":"resp_drain","status":"completed","usage":{"input_tokens":1000,"output_tokens":100,"total_tokens":1100}}}`

type cancellationDrainHarness struct {
	*testHarness
	requestContext chan context.Context
	requestDone    chan struct{}
}

func newCancellationDrainHarness(t *testing.T, handler http.Handler, transport string, timeout time.Duration) *cancellationDrainHarness {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "drain.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := newHarnessWithStore(t, handler, transport, db, nil, func(cfg *config.Config, uc *upstream.Config) {
		cfg.Upstream.CancelDrainTimeoutSeconds = 180
		uc.CancelDrainTimeout = timeout
	})
	observed := &cancellationDrainHarness{testHarness: h, requestContext: make(chan context.Context, 1), requestDone: make(chan struct{})}
	apiHandler := h.server.Config.Handler
	// Observe the real inbound HTTP context so the late terminal is released
	// only after the gateway has actually received the client's cancellation.
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed.requestContext <- r.Context()
		defer close(observed.requestDone)
		apiHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	t.Cleanup(h.dataPlane.Close)
	h.server = front
	return observed
}

// These 253 synthetic events model an unmetered, unfinished function call.
// No captured request, user prompt, credential, or real response ID is used.
func cancellationDrainUnmeteredEvents() []string {
	events := []string{
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_drain","status":"in_progress","usage":null}}`,
		`{"type":"response.in_progress","sequence_number":1,"response":{"id":"resp_drain","status":"in_progress","usage":null}}`,
		`{"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"id":"fc_drain","type":"function_call","call_id":"call_drain","name":"probe","arguments":"","status":"in_progress"}}`,
	}
	for sequence := 3; sequence < 253; sequence++ {
		events = append(events, fmt.Sprintf(`{"type":"response.function_call_arguments.delta","sequence_number":%d,"item_id":"fc_drain","output_index":0,"delta":"x"}`, sequence))
	}
	return events
}

type cancellationDrainBackend struct {
	releaseTerminal chan struct{}
	releaseOnce     sync.Once
	probeDrain      chan struct{}
	drainObserved   chan struct{}
	requests        atomic.Int32
	progress        atomic.Int32
	keepStreaming   bool
}

func (b *cancellationDrainBackend) release() {
	b.releaseOnce.Do(func() { close(b.releaseTerminal) })
}

func (b *cancellationDrainBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.requests.Add(1)
	var send func(string) error
	var sendProbe func() error
	closed := r.Context().Done()
	if websocket.IsWebSocketUpgrade(r) {
		conn, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		if b.drainObserved != nil {
			var once sync.Once
			conn.SetPongHandler(func(payload string) error {
				if payload == "drain-probe" {
					once.Do(func() { close(b.drainObserved) })
				}
				return nil
			})
		}
		peerClosed := make(chan struct{})
		go func() {
			defer close(peerClosed)
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()
		closed = peerClosed
		send = func(event string) error { return conn.WriteMessage(websocket.TextMessage, []byte(event)) }
		sendProbe = func() error {
			return conn.WriteControl(websocket.PingMessage, []byte("drain-probe"), time.Now().Add(3*time.Second))
		}
	} else {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		send = func(event string) error {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", event); err != nil {
				return err
			}
			w.(http.Flusher).Flush()
			return nil
		}
	}
	for _, event := range cancellationDrainUnmeteredEvents() {
		if err := send(event); err != nil {
			return
		}
	}
	var progress <-chan time.Time
	if b.keepStreaming {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		progress = ticker.C
	}
	probeDrain := b.probeDrain
	for {
		select {
		case <-closed:
			return
		case <-b.releaseTerminal:
			_ = send(cancellationDrainTerminal)
			return
		case <-probeDrain:
			probeDrain = nil
			if err := send(`{"type":"response.function_call_arguments.delta","item_id":"fc_drain","output_index":0,"delta":"x"}`); err != nil {
				return
			}
			if sendProbe != nil {
				if err := sendProbe(); err != nil {
					return
				}
			}
		case <-progress:
			if err := send(`{"type":"response.function_call_arguments.delta","item_id":"fc_drain","output_index":0,"delta":"x"}`); err != nil {
				return
			}
			b.progress.Add(1)
		}
	}
}

func cancelDrainClientAfterPartialOutput(t *testing.T, h *cancellationDrainHarness, waitForInitialEvents bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.server.URL+"/v1/responses", strings.NewReader(cancellationDrainRequest))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d, want 200", resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read partial response: %v", err)
		}
		if strings.Contains(line, `"type":"response.function_call_arguments.delta"`) && (!waitForInitialEvents || strings.Contains(line, `"sequence_number":252`)) {
			break
		}
	}
	serverContext := <-h.requestContext
	cancel()
	_ = resp.Body.Close()
	select {
	case <-serverContext.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("gateway did not observe the actual HTTP client cancellation")
	}
}

func cancellationDrainSettledRecord(t *testing.T, h *cancellationDrainHarness, wantCharges int) store.UsageRecord {
	t.Helper()
	select {
	case <-h.requestDone:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled request did not finish its bounded drain and settlement")
	}
	rows, total, err := h.store.ListUsageRecords(t.Context(), store.UsageFilter{Limit: 10})
	if err != nil || total != 1 || len(rows) != 1 {
		t.Fatalf("cancelled request ledger: total=%d rows=%d err=%v", total, len(rows), err)
	}
	row := rows[0]
	if row.Outcome != "cancelled" || row.StatusCode != 499 {
		t.Fatalf("late upstream completion changed client cancellation into success: outcome=%s status=%d", row.Outcome, row.StatusCode)
	}
	var charges int
	if err := h.store.QueryRowContext(t.Context(), `SELECT count(*) FROM key_charge_events WHERE request_id=?`, row.RequestID).Scan(&charges); err != nil || charges != wantCharges {
		events := map[string]int{}
		captures, _, _ := h.store.ListCaptures(t.Context(), store.CaptureFilter{Limit: 10, IncludePayloads: true})
		for _, capture := range captures {
			for _, frame := range capture.ResponseFrames {
				if frame.Dir == "in" {
					events[frame.Type]++
				}
			}
		}
		t.Fatalf("cancelled settlement count = %d, want %d: %v; input=%v output=%v total=%v cost=%v error=%q upstream_events=%v", charges, wantCharges, err, row.InputTokens, row.OutputTokens, row.TotalTokens, row.CostMicros, row.ErrorMessage, events)
	}
	return row
}

func TestCancellationDrainLateUsageSettlesOnce(t *testing.T) {
	for _, transport := range []string{"sse", "websocket-cached"} {
		t.Run(transport, func(t *testing.T) {
			backend := &cancellationDrainBackend{releaseTerminal: make(chan struct{})}
			t.Cleanup(backend.release)
			h := newCancellationDrainHarness(t, backend, transport, 180*time.Second)
			cancelDrainClientAfterPartialOutput(t, h, false)
			backend.release()
			row := cancellationDrainSettledRecord(t, h, 1)
			if row.InputTokens == nil || *row.InputTokens != 1000 || row.OutputTokens == nil || *row.OutputTokens != 100 || row.TotalTokens == nil || *row.TotalTokens != 1100 || row.CostMicros == nil || *row.CostMicros <= 0 {
				t.Fatalf("late terminal usage was lost or duplicated: %+v", row)
			}
			if backend.requests.Load() != 1 {
				t.Fatalf("cancelled generation was replayed: requests=%d", backend.requests.Load())
			}
			windows, err := h.store.KeyBudgetStatus(t.Context(), row.APIKeyID, row.CompletedAt)
			if err != nil || len(windows) != 2 {
				t.Fatalf("read settled budgets: %+v, %v", windows, err)
			}
			for _, window := range windows {
				if window.UsedMicros != *row.CostMicros {
					t.Errorf("%s budget = %d, want one charge %d", window.Period, window.UsedMicros, *row.CostMicros)
				}
			}
		})
	}
}

func TestCancellationDrainDeadlineWithoutUsageRemainsUnknown(t *testing.T) {
	for _, transport := range []string{"sse", "websocket-cached"} {
		t.Run(transport, func(t *testing.T) {
			backend := &cancellationDrainBackend{releaseTerminal: make(chan struct{}), keepStreaming: true}
			t.Cleanup(backend.release)
			h := newCancellationDrainHarness(t, backend, transport, 150*time.Millisecond)
			// Keep fixture setup outside the short drain budget, even under the
			// race detector; the function call is still unfinished and unmetered.
			cancelDrainClientAfterPartialOutput(t, h, true)
			row := cancellationDrainSettledRecord(t, h, 0)
			if row.InputTokens != nil || row.CachedTokens != nil || row.CacheWriteTokens != nil || row.OutputTokens != nil || row.ReasoningTokens != nil || row.TotalTokens != nil || row.CostMicros != nil || row.CostSource != "unknown" {
				t.Fatalf("unmetered cancellation became known zero usage: %+v", row)
			}
			var details map[string]any
			if err := json.Unmarshal([]byte(row.BillingDetails), &details); err != nil || details["unavailable_reason"] != "missing_usage" {
				t.Fatalf("missing usage reason was lost: %v, %v", details, err)
			}
			if backend.requests.Load() != 1 || backend.progress.Load() == 0 {
				t.Fatalf("expected one bounded drain despite ongoing events: requests=%d progress=%d", backend.requests.Load(), backend.progress.Load())
			}
		})
	}
}

func TestCancellationDrainDownstreamWebsocket(t *testing.T) {
	for _, finish := range []string{"late_usage", "shutdown"} {
		t.Run(finish, func(t *testing.T) {
			backend := &cancellationDrainBackend{releaseTerminal: make(chan struct{}), probeDrain: make(chan struct{}), drainObserved: make(chan struct{})}
			t.Cleanup(backend.release)
			h := newCancellationDrainHarness(t, backend, "websocket-cached", 180*time.Second)
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.server.URL, "http")+"/v1/responses", http.Header{"Authorization": []string{"Bearer " + h.key}})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			// Initial rule/catalog setup is outside the drain budget and can be
			// slower under the race detector or a concurrent full-suite run.
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			if err := conn.WriteMessage(websocket.TextMessage, []byte(cancellationDrainRequest)); err != nil {
				t.Fatal(err)
			}
			for {
				_, message, err := conn.ReadMessage()
				if err != nil {
					t.Fatalf("read partial WebSocket response: %v", err)
				}
				if strings.Contains(string(message), `"type":"response.function_call_arguments.delta"`) {
					break
				}
			}
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			if err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(3*time.Second)); err != nil {
				t.Fatal(err)
			}
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
						t.Fatalf("WebSocket close was not acknowledged: %v", err)
					}
					break
				}
			}
			_ = conn.Close()
			// An HTTP request's context does not observe a hijacked socket close.
			// After the Close acknowledgement, any downstream write fails. The
			// upstream delta followed by Ping proves Pi continued its read loop
			// past that failure before the terminal is released, without sleeps.
			close(backend.probeDrain)
			select {
			case <-backend.drainObserved:
			case <-time.After(3 * time.Second):
				t.Fatal("gateway closed the upstream instead of draining after downstream WebSocket close")
			}
			wantCharges := 1
			if finish == "shutdown" {
				wantCharges = 0
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				if err := h.dataPlane.Shutdown(ctx); err != nil {
					t.Fatalf("shutdown did not abort the active 180-second drain: %v", err)
				}
			} else {
				backend.release()
			}
			row := cancellationDrainSettledRecord(t, h, wantCharges)
			if row.ClientTransport != "ws" || backend.requests.Load() != 1 {
				t.Fatalf("wrong transport or replayed generation: client=%s requests=%d", row.ClientTransport, backend.requests.Load())
			}
			if finish == "late_usage" {
				if row.TotalTokens == nil || *row.TotalTokens != 1100 || row.CostMicros == nil || *row.CostMicros <= 0 {
					t.Fatalf("downstream WebSocket cancellation lost late usage: %+v", row)
				}
			} else if row.TotalTokens != nil || row.CostMicros != nil {
				t.Fatalf("shutdown manufactured usage during drain: %+v", row)
			}
		})
	}
}

func TestCancellationDrainDoesNotSubmitAfterCancelledWebsocketSetup(t *testing.T) {
	started, closed := make(chan struct{}), make(chan struct{})
	var handshakes, generations atomic.Int32
	h := newCancellationDrainHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			generations.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		handshakes.Add(1)
		close(started)
		<-r.Context().Done()
		close(closed)
	}), "websocket", 180*time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.server.URL+"/v1/responses", strings.NewReader(cancellationDrainRequest))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	req.Header.Set("Content-Type", "application/json")
	clientDone := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			err = fmt.Errorf("gateway returned HTTP %s before setup cancellation", resp.Status)
		}
		clientDone <- err
	}()
	// Cold rule loading and request preparation happen before the handshake.
	// They use the normal fixture setup budget; the cancellation deadline starts
	// only after the backend confirms setup has begun.
	setupTimer := time.NewTimer(unifiedRulesSetupTimeout)
	defer setupTimer.Stop()
	select {
	case <-started:
	case err := <-clientDone:
		t.Fatalf("client returned before upstream WebSocket setup: %v", err)
	case <-setupTimer.C:
		t.Fatal("upstream WebSocket setup did not begin")
	}
	cancel()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("unsubmitted WebSocket setup incorrectly entered cancellation drain")
	}
	select {
	case <-clientDone:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled HTTP client did not return")
	}
	cancellationDrainSettledRecord(t, h, 0)
	if handshakes.Load() != 1 || generations.Load() != 0 {
		t.Fatalf("cancelled setup started or replayed a generation: handshakes=%d generations=%d", handshakes.Load(), generations.Load())
	}
}

func TestCancellationDrainDoesNotSubmitAlreadyCancelledRequest(t *testing.T) {
	var generations atomic.Int32
	h := newCancellationDrainHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		generations.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}), "sse", 180*time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(cancellationDrainRequest)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+h.key)
	req.Header.Set("Content-Type", "application/json")
	h.server.Config.Handler.ServeHTTP(httptest.NewRecorder(), req)
	if generations.Load() != 0 {
		t.Fatalf("already-cancelled request generated upstream work: %d", generations.Load())
	}
	var charges int
	if err := h.store.QueryRowContext(t.Context(), `SELECT count(*) FROM key_charge_events`).Scan(&charges); err != nil || charges != 0 {
		t.Fatalf("already-cancelled request was charged: %d, %v", charges, err)
	}
}
