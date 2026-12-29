package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// CI uses a multi-MiB case above the 2 MiB default. The opt-in reproduces the
// production-sized wire frame exactly using only generated, nonprivate content.
func TestWSProxyLargeImageHistoryWire(t *testing.T) {
	target := 3 << 20
	if os.Getenv("PI_GATEWAY_TEST_CAPTURE_SCALE") == "1" {
		target = 45773642
	}
	h := newWSProxyReuseHarness(t, true, func(string) (string, bool) { return "", false })
	h.client.cfg.ConnectTimeout = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	items := make([]any, 366)
	img := func(u string) any {
		return map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_image", "image_url": u, "detail": "auto"}}}
	}
	for i := range items {
		items[i] = fmt.Sprintf("synthetic history %d", i)
	}
	for i := 0; i < 53; i++ {
		items[i] = img("data:image/png;base64," + strings.Repeat(string(byte('A'+i%26)), (target/53-1024)/4*4))
	}
	// Pad an ordinary synthetic text item so the first wire frame is exactly target bytes.
	body := func(items []any) []byte { return mustJSON(t, map[string]any{"model": "m", "input": items}) }
	wireOverhead := len(`,"type":"response.create"`)
	n := target - len(body(items)) - wireOverhead
	if n < 0 {
		t.Fatal("fixture exceeds intended wire size")
	}
	items[len(items)-1] = items[len(items)-1].(string) + strings.Repeat("x", n)
	req := *h.req
	req.Body = body(items)
	sink := &wireByteCounts{}
	req.Sink = sink
	run := func() {
		t.Helper()
		_, err := h.client.Stream(ctx, &req, func(*Event) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
	}
	run()
	first := h.nextFrame(websocket.TextMessage, 1).request.body
	if len(first["input"].([]any)) != 366 || sink.creates != 1 || sink.last != target {
		t.Fatalf("first wire: creates=%d bytes=%d", sink.creates, sink.last)
	}
	h.client.pool.mu.Lock()
	retained := h.client.pool.totalBaselineBytes
	h.client.pool.mu.Unlock()
	next := img("data:image/png;base64,QUJD")
	req.Body = body(append(items, "answer", next))
	run()
	h.nextFrame(websocket.PingMessage, 1)
	second := <-h.frames
	t.Logf("first=%d bytes (53 images); second=%d bytes; retained=%d; upstream sockets=%d; creates=%d", target, sink.last, retained, h.dials.Load(), h.creates.Load())
	if retained <= 0 || retained > 1024 {
		t.Fatalf("large input retained %d bytes, want compact baseline", retained)
	}
	if second.kind != websocket.TextMessage || second.request.connection != 1 || sink.creates != 2 || sink.last >= 1024 ||
		second.request.body["previous_response_id"] != "r1" || !jsonEqual(second.request.body["input"], []any{next}) {
		t.Fatal("expected only the new image on the original socket")
	}
	h.assertTraffic(1, 2)
}

type wireByteCounts struct {
	NopSink
	last, creates int
}

func (s *wireByteCounts) OnFrame(dir, kind, event string, raw []byte, _ map[string]any) {
	if dir == "out" && kind == "ws_frame" && event == "response.create" {
		s.last = len(raw)
		s.creates++
	}
}

func TestHistoricalInputDigestRejectsSemanticChanges(t *testing.T) {
	first := []byte(`{"model":"m","input":[{"role":"user","type":"message","content":[{"type":"input_image","image_url":"data:image/png;base64,QUJD","detail":"auto"},{"type":"input_image","image_url":"data:image/png;base64,REVG"}],"annotations":[],"id":"input-id"},{"type":"function_call_output","call_id":"c","output":{"n":9007199254740992}}]}`)
	shape, input, ok := bodyExceptInput(first)
	if !ok {
		t.Fatal("invalid fixture")
	}
	c := &wsContinuation{bodyExceptInput: shape, lastInput: input, lastResponseItems: []any{}, lastResponseID: "r1"}
	c.size()
	for _, p := range [][2]string{{"QUJD", "QUJE"}, {"auto", "high"}, {"input-id", "edited-id"}, {"9007199254740992", "9007199254740993"}, {`,"annotations":[]`, ""}} {
		changed := bytes.Replace(first, []byte(p[0]), []byte(p[1]), 1)
		if _, why := buildDeltaBodyWithReason(changed, c); why != "input_prefix_mismatch" {
			t.Fatalf("changed %q matched: %s", p[0], why)
		}
	}
	reordered := append([]any(nil), input...)
	reordered[0], reordered[1] = reordered[1], reordered[0]
	if _, why := buildDeltaBodyWithReason(mustJSON(t, map[string]any{"model": "m", "input": reordered}), c); why != "input_prefix_mismatch" {
		t.Fatal("reordered history matched")
	}
	for _, raw := range []string{`{"model":"m","input":"not a list"}`, `{"model":"m","input":null}`, `{"model":"m","input":[]}{}`} {
		if _, _, ok := bodyExceptInput([]byte(raw)); ok {
			t.Fatal("non-list or malformed input became an empty baseline")
		}
	}
	newItem := map[string]any{"type": "function_call_output", "output": json.Number("9007199254740993")}
	b, ok := buildDeltaBody(mustJSON(t, map[string]any{"model": "m", "input": append(input, newItem)}), c)
	if !ok || !bytes.Contains(b, []byte("9007199254740993")) {
		t.Fatal("new item's number was changed")
	}
}

func TestOutputBaselineDoesNotRoundOpaqueNumbers(t *testing.T) {
	out := responseItemsFromTerminal([]byte(`{"response":{"output":[{"type":"unfamiliar","number":9007199254740993}]}}`))
	shape, input, _ := bodyExceptInput([]byte(`{"model":"m","input":[]}`))
	c := &wsContinuation{bodyExceptInput: shape, lastInput: input, lastResponseItems: out, lastResponseID: "r1"}
	c.size()
	for _, tc := range []struct {
		n    string
		want bool
	}{{"9007199254740993", true}, {"9007199254740992", false}} {
		req := []byte(`{"model":"m","input":[{"type":"unfamiliar","number":` + tc.n + `},"next"]}`)
		if _, ok := buildDeltaBody(req, c); ok != tc.want {
			t.Fatalf("output replay %s matched=%v", tc.n, ok)
		}
	}
}

func TestWSSilentPongAmbiguousSendDoesNotReplay(t *testing.T) {
	for _, silent := range []bool{false, true} {
		t.Run(fmt.Sprintf("silent=%v", silent), func(t *testing.T) {
			release := make(chan struct{})
			f := newContinuationFixture(t, func(ws *websocket.Conn, _ int64, n int64) bool {
				ws.SetPingHandler(func(string) error { return nil })
				if n == 1 {
					return true
				}
				if silent {
					<-release
				}
				return false // create was received, but no business event was sent
			})
			defer close(release)
			p := newWSProxyFixture(t, false, f.server.Listener.Addr().String(), "")
			req := continuationRequest(1, "silent-drop")
			req.ProxyURL = p.server.URL
			c := testClient(t, f.server.URL)
			c.cfg.ConnectTimeout = 60 * time.Millisecond
			c.cfg.IdleTimeout = 100 * time.Millisecond
			runContinuation(t, c, req)
			<-f.frames
			req.Body = []byte(fallbackFullInput)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			_, err := c.Stream(ctx, req, func(*Event) error { return nil })
			if err == nil || (silent && !IsIdleTimeoutError(err)) {
				t.Fatalf("missing or incorrect transport error: %v", err)
			}
			frame := <-f.frames
			if frame.connection != 1 || frame.body["previous_response_id"] != "r1" || f.dials.Load() != 1 || f.requests.Load() != 2 || f.httpCalls.Load() != 0 {
				t.Fatal("ambiguous create was replayed")
			}
		})
	}
}

func TestWSAutomaticImagePrefixNeverCrossesALane(t *testing.T) {
	for _, kind := range []string{"scope", "client_key", "account", "credential"} {
		t.Run(kind, func(t *testing.T) {
			f := newContinuationFixture(t, nil)
			c := testClient(t, f.server.URL)
			req := continuationRequest(1, "first-scope")
			image := map[string]any{"type": "input_image", "image_url": "data:image/png;base64,QUJD"}
			req.Body = mustJSON(t, map[string]any{"model": "m", "input": []any{image}})
			runContinuation(t, c, req)
			first := <-f.frames
			next := *req
			switch kind {
			case "scope":
				next.PoolSessionID = "another-scope"
			case "client_key":
				next.ClientKeyID++
			case "account":
				next.AccountID++
			case "credential":
				next.WSHeaders = next.WSHeaders.Clone()
				next.WSHeaders.Set("Authorization", "Bearer other-synthetic-test-key")
			}
			input := []any{image, "answer", "new"}
			next.Body = mustJSON(t, map[string]any{"model": "m", "input": input})
			runContinuation(t, c, &next)
			second := <-f.frames
			if second.connection == first.connection || second.body["previous_response_id"] != nil || !jsonEqual(second.body["input"], input) {
				t.Fatalf("%s boundary reused a parent or suppressed content", kind)
			}
		})
	}
}
