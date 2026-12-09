package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const fallbackFullInput = `{"model":"m","input":["one","answer","two"]}`

type fallbackWireResponder func(*websocket.Conn, int64) bool
type fallbackUpgradeGate func(http.ResponseWriter, *http.Request, int64) bool

type fallbackWireBackend struct {
	server                *httptest.Server
	dials, creates, posts atomic.Int64
	frames                chan observedRequest
	httpBodies            chan map[string]any
	respond               fallbackWireResponder
	beforeUpgrade         fallbackUpgradeGate
}

func (b *fallbackWireBackend) serve(w http.ResponseWriter, r *http.Request) {
	if !websocket.IsWebSocketUpgrade(r) {
		b.serveHTTP(w, r)
		return
	}
	connection := b.dials.Add(1)
	if b.beforeUpgrade != nil && !b.beforeUpgrade(w, r, connection) {
		return
	}
	socket, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer socket.Close()
	b.serveSocket(socket, connection)
}

func (b *fallbackWireBackend) serveHTTP(w http.ResponseWriter, r *http.Request) {
	b.posts.Add(1)
	var body map[string]any
	if json.NewDecoder(r.Body).Decode(&body) != nil {
		http.Error(w, "invalid HTTP body", http.StatusBadRequest)
		return
	}
	b.httpBodies <- body
	w.Header().Set("Content-Type", "text/event-stream")
	payload, _ := json.Marshal(fallbackWireTerminal("http-fallback", 40))
	_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
}

func (b *fallbackWireBackend) serveSocket(socket *websocket.Conn, connection int64) {
	for {
		var body map[string]any
		if socket.ReadJSON(&body) != nil {
			return
		}
		create := b.creates.Add(1)
		b.frames <- observedRequest{connection: connection, body: body}
		if b.respond != nil && !b.respond(socket, create) {
			return
		}
		if socket.WriteJSON(fallbackWireTerminal(fmt.Sprintf("r%d", create), create*10)) != nil {
			return
		}
	}
}

func fallbackWireTerminal(id string, input int64) map[string]any {
	return map[string]any{"type": EventResponseCompleted, "response": map[string]any{
		"id": id, "status": "completed", "output": []any{"answer"},
		"usage": map[string]any{"input_tokens": input, "output_tokens": 3, "total_tokens": input + 3},
	}}
}

func fallbackWireReject(socket *websocket.Conn) bool {
	_ = socket.WriteJSON(map[string]any{"type": EventError, "code": "previous_response_not_found"})
	return false
}

type fallbackWireHarness struct {
	ctx    context.Context
	client *Client
	req    *Request
	store  *continuationStore
	wire   *fallbackWireBackend
}

func newFallbackWireHarness(t *testing.T, respond fallbackWireResponder, gate fallbackUpgradeGate) *fallbackWireHarness {
	t.Helper()
	b := &fallbackWireBackend{frames: make(chan observedRequest, 16), httpBodies: make(chan map[string]any, 4), respond: respond, beforeUpgrade: gate}
	b.server = httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(b.server.Close)
	c := testClient(t, b.server.URL)
	// Synchronization uses explicit channels; cold CI setup gets its own budget.
	c.cfg.IdleTimeout, c.cfg.ConnectTimeout = 30*time.Second, 30*time.Second
	c.pool.idleTimeout = 30 * time.Second
	shared := &continuationStore{}
	c.cfg.Sessions = shared
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	req := continuationRequest(1, "fallback-wire")
	if _, err := c.Stream(ctx, req, func(*Event) error { return nil }); err != nil {
		t.Fatalf("seed continuation: %v", err)
	}
	h := &fallbackWireHarness{ctx: ctx, client: c, req: req, store: shared, wire: b}
	h.nextFrame(t)
	return h
}

func (h *fallbackWireHarness) fullRequest() *Request {
	req := *h.req
	req.Body = []byte(fallbackFullInput)
	return &req
}

func (h *fallbackWireHarness) nextFrame(t *testing.T) observedRequest {
	t.Helper()
	select {
	case frame := <-h.wire.frames:
		return frame
	case <-h.ctx.Done():
		t.Fatalf("missing upstream frame: %v", h.ctx.Err())
		return observedRequest{}
	}
}

func (h *fallbackWireHarness) assertTraffic(t *testing.T, creates, dials, posts int64) {
	t.Helper()
	if h.wire.creates.Load() != creates || h.wire.dials.Load() != dials || h.wire.posts.Load() != posts {
		t.Fatalf("upstream traffic creates/dials/posts=%d/%d/%d, want %d/%d/%d", h.wire.creates.Load(), h.wire.dials.Load(), h.wire.posts.Load(), creates, dials, posts)
	}
}

func (h *fallbackWireHarness) assertParentUnavailable(t *testing.T, id string) {
	t.Helper()
	if _, err := h.client.ResolveContinuation(h.ctx, h.req.ClientKeyID, id); !errors.Is(err, ErrContinuationUnavailable) {
		t.Fatalf("rejected parent %q remains resolvable: %v", id, err)
	}
}

type fallbackWireFrame struct {
	dir, kind, eventType string
	raw                  []byte
	parsed               bool
}

type fallbackWireSink struct {
	NopSink
	frames  []fallbackWireFrame
	usage   []Usage
	ids     []string
	onFrame func(string, string)
}

func (s *fallbackWireSink) OnFrame(dir, kind, eventType string, raw []byte, parsed map[string]any) {
	s.frames = append(s.frames, fallbackWireFrame{dir, kind, eventType, bytes.Clone(raw), parsed != nil})
	if s.onFrame != nil {
		s.onFrame(kind, eventType)
	}
}

func (s *fallbackWireSink) OnUsage(usage Usage)    { s.usage = append(s.usage, usage) }
func (s *fallbackWireSink) OnResponseID(id string) { s.ids = append(s.ids, id) }

func assertFallbackDiagnostics(t *testing.T, sink *fallbackWireSink) {
	t.Helper()
	diagnostics, markers, sent := 0, 0, 0
	for _, frame := range sink.frames {
		switch {
		case frame.kind == "ws_error":
			diagnostics++
			assertFallbackRejectionFrame(t, frame)
		case frame.kind == "transport" && frame.eventType == "fallback_full":
			markers++
		case frame.dir == "out" && frame.eventType == "response.create":
			sent++
		}
	}
	if diagnostics != 1 || markers != 1 || sent != 2 {
		t.Fatalf("diagnostic/marker/create capture counts=%d/%d/%d, want 1/1/2", diagnostics, markers, sent)
	}
}

func assertFallbackRejectionFrame(t *testing.T, frame fallbackWireFrame) {
	t.Helper()
	if frame.dir != "in" || frame.parsed || !bytes.Contains(frame.raw, []byte("previous_response_not_found")) {
		t.Fatalf("rejection lost diagnostic-only raw capture: %+v", frame)
	}
}

func assertFallbackDelta(t *testing.T, frame observedRequest, parent, input string) {
	t.Helper()
	if frame.body["previous_response_id"] != parent || !reflect.DeepEqual(frame.body["input"], []any{input}) {
		t.Fatalf("wrong continuation delta: %+v", frame)
	}
}

func TestWSContinuationFallbackReplacesSocketAndRebuildsBaseline(t *testing.T) {
	h := newFallbackWireHarness(t, func(socket *websocket.Conn, create int64) bool {
		if create == 2 {
			return fallbackWireReject(socket)
		}
		return true
	}, nil)
	req := h.fullRequest()
	sink := &fallbackWireSink{}
	req.Sink = sink
	var delivered []string
	_, err := h.client.Stream(h.ctx, req, func(event *Event) error { delivered = append(delivered, event.Type); return nil })
	if err != nil {
		t.Fatalf("complete-input recovery failed: %v", err)
	}
	rejected, full := h.nextFrame(t), h.nextFrame(t)
	assertFallbackDelta(t, rejected, "r1", "two")
	if full.connection == rejected.connection || full.body["previous_response_id"] != nil || !reflect.DeepEqual(full.body["input"], []any{"one", "answer", "two"}) {
		t.Fatalf("recovery did not use complete input on a fresh connection: %+v", full)
	}
	assertFallbackCompletedDelivery(t, req, delivered, sink)
	assertFallbackDiagnostics(t, sink)
	h.assertTraffic(t, 3, 2, 0)
	h.assertParentUnavailable(t, "r1")
	if _, err := h.client.ResolveContinuation(h.ctx, 1, "r3"); err != nil || h.store.writes.Load() != 2 {
		t.Fatalf("successful retry parent missing or extra shared commit: %v writes=%d", err, h.store.writes.Load())
	}
	assertFallbackRebuiltBaseline(t, h, req, full.connection)
}

func assertFallbackCompletedDelivery(t *testing.T, req *Request, delivered []string, sink *fallbackWireSink) {
	t.Helper()
	if string(req.Body) != fallbackFullInput || !reflect.DeepEqual(delivered, []string{EventResponseCompleted}) {
		t.Fatalf("request mutated or rejection delivered: body=%s events=%v", req.Body, delivered)
	}
	if len(sink.usage) != 1 || !sink.usage[0].HasUsage || sink.usage[0].InputTokens != 30 || !reflect.DeepEqual(sink.ids, []string{"r3"}) {
		t.Fatalf("rejection contaminated final usage/ID: usage=%+v ids=%v", sink.usage, sink.ids)
	}
}

func assertFallbackRebuiltBaseline(t *testing.T, h *fallbackWireHarness, req *Request, connection int64) {
	t.Helper()
	req.Sink = nil
	req.Body = []byte(`{"model":"m","input":["one","answer","two","answer","three"]}`)
	if _, err := h.client.Stream(h.ctx, req, func(*Event) error { return nil }); err != nil {
		t.Fatal(err)
	}
	next := h.nextFrame(t)
	assertFallbackDelta(t, next, "r3", "three")
	if next.connection != connection {
		t.Fatal("successful recovery did not rebuild the fresh socket baseline")
	}
	h.assertTraffic(t, 4, 2, 0)
}

func TestWSContinuationFallbackStopsAfterFullRejection(t *testing.T) {
	h := newFallbackWireHarness(t, func(socket *websocket.Conn, create int64) bool {
		return create == 1 || fallbackWireReject(socket)
	}, nil)
	req := h.fullRequest()
	sink := &fallbackWireSink{}
	req.Sink = sink
	var delivered []string
	_, err := h.client.Stream(h.ctx, req, func(event *Event) error { delivered = append(delivered, event.Type); return nil })
	if !IsPreviousResponseNotFound(err) || !reflect.DeepEqual(delivered, []string{EventError}) {
		t.Fatalf("final rejection missing or first rejection leaked: %v events=%v", err, delivered)
	}
	h.assertTraffic(t, 3, 2, 0)
	assertFallbackDiagnostics(t, sink)
	h.assertParentUnavailable(t, "r1")
	if h.store.writes.Load() != 1 {
		t.Fatal("failed full retry committed a parent")
	}
	assertNoPoolResources(t, h.client)
}

type fallbackNoReplayCase struct {
	name       string
	explicit   bool
	prelude    map[string]any
	errorExtra map[string]any
	eof        bool
}

func TestWSContinuationFallbackDoesNotReplayUnsafeFailures(t *testing.T) {
	for _, test := range []fallbackNoReplayCase{
		{name: "explicit-parent", explicit: true},
		{name: "created", prelude: map[string]any{"type": "response.created", "response": map[string]any{"id": "accepted"}}},
		{name: "output", prelude: map[string]any{"type": "response.output_text.delta", "delta": "started"}},
		{name: "usage", errorExtra: map[string]any{"usage": map[string]any{"input_tokens": 20, "output_tokens": 2, "total_tokens": 22}}},
		{name: "response-object", errorExtra: map[string]any{"response": map[string]any{"id": "accepted"}}},
		{name: "network-eof", eof: true},
	} {
		t.Run(test.name, func(t *testing.T) { runFallbackNoReplayCase(t, test) })
	}
}

func runFallbackNoReplayCase(t *testing.T, test fallbackNoReplayCase) {
	t.Helper()
	h := newFallbackWireHarness(t, test.respond, nil)
	req := h.fullRequest()
	if test.explicit {
		req = explicitRequest(t, h.req, "r1", []any{"two"})
	}
	sink := &fallbackWireSink{}
	req.Sink = sink
	errorEvents := 0
	_, err := h.client.Stream(h.ctx, req, func(event *Event) error {
		if event.Type == EventError {
			errorEvents++
		}
		return nil
	})
	if err == nil || (!test.eof && errorEvents != 1) {
		t.Fatalf("unsafe request failure not preserved: %v error events=%d", err, errorEvents)
	}
	h.assertTraffic(t, 2, 1, 0)
	h.assertParentUnavailable(t, "r1")
	h.assertParentUnavailable(t, "accepted")
	test.assertUsage(t, sink)
	assertNoPoolResources(t, h.client)
}

func (test fallbackNoReplayCase) respond(socket *websocket.Conn, create int64) bool {
	if create != 2 {
		return true
	}
	if test.prelude != nil {
		_ = socket.WriteJSON(test.prelude)
	}
	if test.eof {
		return false
	}
	rejection := map[string]any{"type": EventError, "code": "previous_response_not_found"}
	for key, value := range test.errorExtra {
		rejection[key] = value
	}
	_ = socket.WriteJSON(rejection)
	return false
}

func (test fallbackNoReplayCase) assertUsage(t *testing.T, sink *fallbackWireSink) {
	t.Helper()
	if test.name == "usage" && (len(sink.usage) != 1 || !sink.usage[0].HasUsage || sink.usage[0].TotalTokens != 22) {
		t.Fatalf("real failed usage was discarded: %+v", sink.usage)
	}
}

func TestWSContinuationFallbackCancellationBeforeResend(t *testing.T) {
	h := newFallbackWireHarness(t, func(socket *websocket.Conn, create int64) bool {
		return create == 1 || fallbackWireReject(socket)
	}, nil)
	h.client.cfg.CancelDrainTimeout = 30 * time.Second
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	req := h.fullRequest()
	req.Sink = &fallbackWireSink{onFrame: func(kind, _ string) {
		if kind == "ws_error" {
			cancel()
		}
	}}
	callbacks := 0
	_, err := h.client.Stream(ctx, req, func(*Event) error { callbacks++; return nil })
	if !errors.Is(err, context.Canceled) || callbacks != 0 {
		t.Fatalf("cancelled recovery delivered or lost cancellation: %v callbacks=%d", err, callbacks)
	}
	h.assertTraffic(t, 2, 1, 0)
	h.assertParentUnavailable(t, "r1")
	assertNoPoolResources(t, h.client)
}

func fallbackStreamAsync(ctx context.Context, client *Client, req *Request) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := client.Stream(ctx, req, func(*Event) error { return nil })
		done <- err
	}()
	return done
}

func awaitFallbackHandshake(t *testing.T, ctx context.Context, started <-chan struct{}, done <-chan error) {
	t.Helper()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("stream ended before replacement handshake: %v", err)
	case <-ctx.Done():
		t.Fatalf("replacement handshake did not start: %v", ctx.Err())
	}
}

func TestWSContinuationFallbackCancellationInterruptsReplacementHandshake(t *testing.T) {
	started := make(chan struct{})
	h := newFallbackWireHarness(t, func(socket *websocket.Conn, create int64) bool {
		return create == 1 || fallbackWireReject(socket)
	}, func(_ http.ResponseWriter, r *http.Request, connection int64) bool {
		if connection == 2 {
			close(started)
			<-r.Context().Done()
			return false
		}
		return true
	})
	h.client.cfg.CancelDrainTimeout = 30 * time.Second
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	done := fallbackStreamAsync(ctx, h.client, h.fullRequest())
	awaitFallbackHandshake(t, h.ctx, started, done)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("replacement handshake cancellation: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("rejected generation kept a replacement handshake alive in its usage drain")
	}
	h.assertTraffic(t, 2, 2, 0)
	h.assertParentUnavailable(t, "r1")
	assertNoPoolResources(t, h.client)
}

func awaitFallbackWaiter(t *testing.T, h *fallbackWireHarness, key string) {
	t.Helper()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		h.client.pool.mu.Lock()
		slot := h.client.pool.slots[key]
		queued := slot != nil && len(slot.waiters) == 1
		h.client.pool.mu.Unlock()
		if queued {
			return
		}
		select {
		case <-tick.C:
		case <-h.ctx.Done():
			t.Fatalf("same-lane waiter never queued: %v", h.ctx.Err())
		}
	}
}

func TestWSContinuationFallbackRetainsLeaseAndCapacity(t *testing.T) {
	started, allow := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(allow) })
	defer release()
	h := newFallbackWireHarness(t, func(socket *websocket.Conn, create int64) bool {
		if create == 2 {
			return fallbackWireReject(socket)
		}
		return true
	}, fallbackReplacementUpgradeGate(started, allow))
	h.client.pool.maxConnections = 1
	first := fallbackStreamAsync(h.ctx, h.client, h.fullRequest())
	awaitFallbackHandshake(t, h.ctx, started, first)
	h.assertParentUnavailable(t, "r1")
	other := continuationRequest(2, "other-lane")
	if _, err := h.client.Stream(h.ctx, other, func(*Event) error { return nil }); !errors.Is(err, ErrPoolBusy) {
		t.Fatalf("replacement failed to reserve global capacity: %v", err)
	}
	next := h.fullRequest()
	next.Body = []byte(`{"model":"m","input":["one","answer","two","answer","three"]}`)
	waiter := fallbackStreamAsync(h.ctx, h.client, next)
	awaitFallbackWaiter(t, h, h.client.requestPoolKey(next))
	release()
	if err := <-first; err != nil {
		t.Fatalf("recovery failed: %v", err)
	}
	if err := <-waiter; err != nil {
		t.Fatalf("queued request failed: %v", err)
	}
	rejected, full, queued := h.nextFrame(t), h.nextFrame(t), h.nextFrame(t)
	assertFallbackDelta(t, rejected, "r1", "two")
	if full.body["previous_response_id"] != nil || !reflect.DeepEqual(full.body["input"], []any{"one", "answer", "two"}) {
		t.Fatalf("waiter overtook full retry: %+v", full)
	}
	assertFallbackDelta(t, queued, "r3", "three")
	if queued.connection != full.connection || full.connection == rejected.connection {
		t.Fatalf("wrong connection order: rejected=%d full=%d queued=%d", rejected.connection, full.connection, queued.connection)
	}
	h.assertTraffic(t, 4, 2, 0)
}

func fallbackReplacementUpgradeGate(started chan<- struct{}, allow <-chan struct{}) fallbackUpgradeGate {
	return func(_ http.ResponseWriter, r *http.Request, connection int64) bool {
		if connection != 2 {
			return true
		}
		close(started)
		select {
		case <-allow:
			return true
		case <-r.Context().Done():
			return false
		}
	}
}

func TestWSContinuationFallbackReplacementHandshakeAllowsHTTP(t *testing.T) {
	h := newFallbackWireHarness(t, func(socket *websocket.Conn, create int64) bool {
		return create == 1 || fallbackWireReject(socket)
	}, rejectFallbackReplacementUpgrade)
	var delivered []string
	result, err := h.client.Stream(h.ctx, h.fullRequest(), func(event *Event) error { delivered = append(delivered, event.Type); return nil })
	if err != nil || result.Transport != "sse" || result.FallbackFrom != "websocket" || !reflect.DeepEqual(delivered, []string{EventResponseCompleted}) {
		t.Fatalf("safe HTTP fallback failed: result=%+v error=%v events=%v", result, err, delivered)
	}
	h.assertTraffic(t, 2, 2, 1)
	body := <-h.wire.httpBodies
	if body["previous_response_id"] != nil || body["type"] != nil || !reflect.DeepEqual(body["input"], []any{"one", "answer", "two"}) {
		t.Fatalf("HTTP fallback did not receive original full body: %+v", body)
	}
	h.assertParentUnavailable(t, "r1")
	assertNoPoolResources(t, h.client)
}

func rejectFallbackReplacementUpgrade(w http.ResponseWriter, _ *http.Request, connection int64) bool {
	if connection == 2 {
		http.Error(w, "WS temporarily unavailable", http.StatusServiceUnavailable)
		return false
	}
	return true
}

func TestWSContinuationFallbackCancellationWhileHTTPDialingDoesNotDispatch(t *testing.T) {
	h := newFallbackWireHarness(t, func(socket *websocket.Conn, create int64) bool {
		return create == 1 || fallbackWireReject(socket)
	}, rejectFallbackReplacementUpgrade)
	entered, stopDial := make(chan struct{}), make(chan struct{})
	defer close(stopDial)
	h.client.cfg.SSEURL = "http://fallback-dial.invalid/responses"
	h.client.cfg.CancelDrainTimeout = 30 * time.Second
	h.client.factory.BaseDialer = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "fallback-dial.invalid:80" {
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}
		close(entered)
		// net/http may keep an unused dial alive for connection reuse. The test
		// always releases that goroutine, without ever supplying a connection.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-stopDial:
			return nil, errors.New("test HTTP dial released")
		}
	}
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	done := fallbackStreamAsync(ctx, h.client, h.fullRequest())
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("stream ended before HTTP fallback dial: %v", err)
	case <-h.ctx.Done():
		t.Fatalf("HTTP fallback dial did not start: %v", h.ctx.Err())
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("HTTP fallback dial cancellation: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("rejected generation kept an unsent HTTP fallback alive in its usage drain")
	}
	h.assertTraffic(t, 2, 2, 0)
	h.assertParentUnavailable(t, "r1")
	assertNoPoolResources(t, h.client)
}
