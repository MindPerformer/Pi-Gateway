package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"pi-gateway/internal/egress"
)

const drainDelta = `{"type":"response.output_text.delta","response_id":"drain-response","delta":"text"}`
const drainTerminal = `{"type":"response.completed","response":{"id":"drain-response","status":"completed","output":[],"usage":{"input_tokens":19,"output_tokens":7,"total_tokens":26}}}`

type drainUsageSink struct {
	NopSink
	events     int
	usageCalls int
	usage      Usage
}

func (s *drainUsageSink) OnFrame(dir, kind, _ string, _ []byte, _ map[string]any) {
	if dir == "in" && (kind == "sse_event" || kind == "ws_frame") {
		s.events++
	}
}

func (s *drainUsageSink) OnUsage(usage Usage) { s.usageCalls++; s.usage = usage }

type drainBackend struct {
	server   *httptest.Server
	creates  atomic.Int32
	posts    atomic.Int32
	controls atomic.Int32
}

// The same scripted generation runs over real HTTP/SSE or WebSocket sockets.
// done closes when the gateway closes that upstream attempt, including WS.
func newDrainBackend(t *testing.T, generate func(func(string) error, <-chan struct{})) *drainBackend {
	t.Helper()
	b := &drainBackend{}
	b.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				return
			}
			if _, _, err := conn.ReadMessage(); err != nil {
				_ = conn.Close()
				return
			}
			b.creates.Add(1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
					b.controls.Add(1)
				}
			}()
			defer func() { _ = conn.Close(); <-done }()
			generate(func(event string) error { return conn.WriteMessage(websocket.TextMessage, []byte(event)) }, done)
			return
		}
		b.posts.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		generate(func(event string) error {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", event); err != nil {
				return err
			}
			return http.NewResponseController(w).Flush()
		}, r.Context().Done())
	}))
	t.Cleanup(b.server.Close)
	return b
}

func drainRequest(transport string, sink Sink) *Request {
	req := continuationRequest(1, "cancel-drain-test")
	req.Transport, req.Sink = transport, sink
	return req
}

func assertOneDrainGeneration(t *testing.T, backend *drainBackend, transport string) {
	t.Helper()
	wantWS, wantHTTP := int32(1), int32(0)
	if transport == "sse" {
		wantWS, wantHTTP = 0, 1
	}
	if backend.creates.Load() != wantWS || backend.posts.Load() != wantHTTP || backend.controls.Load() != 0 {
		t.Fatalf("generation replay or unexpected control: ws=%d http=%d controls=%d", backend.creates.Load(), backend.posts.Load(), backend.controls.Load())
	}
}

func TestCancelDrainCollectsOnlyRealUsageAndPreservesCallbackFailures(t *testing.T) {
	for _, transport := range []string{"sse", "websocket-cached"} {
		for _, reason := range []string{"client_cancel", "cancel_inside_callback", "downstream_write", "rule_error"} {
			t.Run(transport+"/"+reason, func(t *testing.T) {
				terminalAllowed := make(chan struct{})
				backend := newDrainBackend(t, func(write func(string) error, done <-chan struct{}) {
					if write(drainDelta) != nil {
						return
					}
					select {
					case <-terminalAllowed:
					case <-done:
						return
					}
					_ = write(drainDelta)
					_ = write(drainTerminal)
				})
				client := testClient(t, backend.server.URL)
				client.cfg.CancelDrainTimeout = time.Second
				shared := &continuationStore{}
				client.cfg.Sessions = shared
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				control := &ResponseControl{}
				ctx = WithResponseControl(ctx, control)
				sink := &drainUsageSink{}
				callbacks := 0
				ruleErr := errors.New("response rule rejected output")
				wantErr := error(context.Canceled)
				if reason == "downstream_write" {
					wantErr = &DownstreamClosedError{Err: io.ErrClosedPipe}
				} else if reason == "rule_error" {
					wantErr = ruleErr
				}
				_, err := client.Stream(ctx, drainRequest(transport, sink), func(*Event) error {
					callbacks++
					if callbacks > 1 {
						return errors.New("callback ran after downstream cancellation")
					}
					defer close(terminalAllowed)
					switch reason {
					case "client_cancel":
						cancel()
						return nil
					case "cancel_inside_callback":
						cancel()
						return ctx.Err()
					default:
						return wantErr
					}
				})
				if !errors.Is(err, wantErr) || callbacks != 1 {
					t.Fatalf("cancellation/callback result: err=%v want=%v callbacks=%d", err, wantErr, callbacks)
				}
				if reason == "rule_error" {
					if sink.usageCalls != 0 {
						t.Fatal("rule error was swallowed as a downstream disconnect")
					}
				} else if sink.events != 3 || sink.usageCalls != 1 || !sink.usage.HasUsage || sink.usage.InputTokens != 19 || sink.usage.OutputTokens != 7 {
					t.Fatalf("late terminal usage missing or duplicated: events=%d calls=%d usage=%+v", sink.events, sink.usageCalls, sink.usage)
				}
				assertOneDrainGeneration(t, backend, transport)
				if transport != "sse" {
					if client.PoolSize() != 0 || shared.writes.Load() != 0 {
						t.Fatalf("abandoned response retained a session: pool=%d shared writes=%d", client.PoolSize(), shared.writes.Load())
					}
					if _, err := client.ResolveContinuation(context.Background(), 1, "drain-response"); !errors.Is(err, ErrContinuationUnavailable) {
						t.Fatalf("undelivered terminal became resumable: %v", err)
					}
					if err := control.Interrupt(context.Background(), "drain-response", "discard_partial_items"); err == nil {
						t.Fatal("abandoned response retained an interrupt target")
					}
				}
			})
		}
	}
}

func TestCancelDrainTotalDeadlineDoesNotExtendWithWebsocketEvents(t *testing.T) {
	backend := newDrainBackend(t, func(write func(string) error, done <-chan struct{}) {
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			if write(drainDelta) != nil {
				return
			}
			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	})
	client := testClient(t, backend.server.URL)
	client.cfg.CancelDrainTimeout = 80 * time.Millisecond
	sink := &drainUsageSink{}
	wantErr := &DownstreamClosedError{Err: io.ErrClosedPipe}
	var canceledAt time.Time
	_, err := client.Stream(context.Background(), drainRequest("websocket-cached", sink), func(*Event) error {
		canceledAt = time.Now()
		return wantErr
	})
	elapsed := time.Since(canceledAt)
	if !errors.Is(err, wantErr) || elapsed < 50*time.Millisecond || elapsed > time.Second {
		t.Fatalf("drain did not honor its fixed total bound: elapsed=%s err=%v", elapsed, err)
	}
	if sink.events < 2 || sink.usageCalls != 0 || sink.usage.HasUsage {
		t.Fatalf("timed-out drain invented usage or stopped on the first event: %+v", sink)
	}
	assertOneDrainGeneration(t, backend, "websocket-cached")
	assertNoPoolResources(t, client)
}

func TestCancelDrainHonorsOriginalDeadlineAndShutdown(t *testing.T) {
	for _, transport := range []string{"sse", "websocket-cached"} {
		for _, stop := range []string{"original_deadline", "service_shutdown", "client_close"} {
			t.Run(transport+"/"+stop, func(t *testing.T) {
				backend := newDrainBackend(t, func(write func(string) error, done <-chan struct{}) {
					_ = write(drainDelta)
					<-done
				})
				client := testClient(t, backend.server.URL)
				client.cfg.CancelDrainTimeout = 2 * time.Second
				parent := context.Background()
				if stop == "original_deadline" {
					var end context.CancelFunc
					parent, end = context.WithTimeout(parent, 80*time.Millisecond)
					defer end()
				}
				ctx, cancel := context.WithCancel(parent)
				defer cancel()
				shutdown, shutdownCancel := context.WithCancel(context.Background())
				defer shutdownCancel()
				ctx = WithCancelDrainAbort(ctx, shutdown)
				started := time.Now()
				_, err := client.Stream(ctx, drainRequest(transport, nil), func(*Event) error {
					cancel()
					if stop == "service_shutdown" {
						shutdownCancel()
					} else if stop == "client_close" {
						client.Close()
					}
					return nil
				})
				if !errors.Is(err, context.Canceled) || time.Since(started) > time.Second {
					t.Fatalf("hard stop waited for the drain timeout: err=%v duration=%s", err, time.Since(started))
				}
				assertOneDrainGeneration(t, backend, transport)
			})
		}
	}
}

func TestCancelDrainCancellationWhileHTTPDialingDoesNotDispatch(t *testing.T) {
	entered := make(chan struct{})
	factory := egress.NewFactory(egress.Options{})
	factory.BaseDialer = func(ctx context.Context, _, _ string) (net.Conn, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	client := New(Config{SSEURL: "http://drain.invalid/responses", CancelDrainTimeout: 2 * time.Second}, factory)
	defer client.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := client.Stream(ctx, drainRequest("sse", nil), func(*Event) error {
			return errors.New("canceled dialing must not generate events")
		})
		finished <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("request did not enter the dialer")
	}
	started := time.Now()
	cancel()
	if err := awaitStreamError(t, finished); !errors.Is(err, context.Canceled) || time.Since(started) > time.Second {
		t.Fatalf("unsent HTTP request started cancellation draining: %v", err)
	}
}

func TestCancelDrainTerminalWriteFailureCannotPublishUsableParent(t *testing.T) {
	backend := newDrainBackend(t, func(write func(string) error, _ <-chan struct{}) { _ = write(drainTerminal) })
	client := testClient(t, backend.server.URL)
	client.cfg.CancelDrainTimeout = time.Second
	shared := &continuationStore{}
	client.cfg.Sessions = shared
	sink := &drainUsageSink{}
	wantErr := &DownstreamClosedError{Err: io.ErrClosedPipe}
	_, err := client.Stream(context.Background(), drainRequest("websocket-cached", sink), func(*Event) error { return wantErr })
	if !errors.Is(err, wantErr) || sink.usageCalls != 1 || !sink.usage.HasUsage {
		t.Fatalf("terminal write failure lost actual usage: err=%v usage=%+v", err, sink)
	}
	// Existing ordering writes shared metadata before terminal delivery, but a
	// failed delivery must never advance the local live-socket readiness gate.
	if shared.writes.Load() != 1 || client.PoolSize() != 0 {
		t.Fatalf("unexpected terminal/session lifetime: writes=%d pool=%d", shared.writes.Load(), client.PoolSize())
	}
	if _, err := client.ResolveContinuation(context.Background(), 1, "drain-response"); !errors.Is(err, ErrContinuationUnavailable) {
		t.Fatalf("failed terminal delivery published a usable parent: %v", err)
	}
	assertOneDrainGeneration(t, backend, "websocket-cached")
}
