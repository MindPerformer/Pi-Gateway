package upstream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pi-gateway/internal/egress"

	"github.com/gorilla/websocket"
)

type wsProxyFixture struct {
	server      *httptest.Server
	requests    chan *http.Request
	connects    atomic.Int32
	firstTunnel chan wsProxyTunnel
}

type wsProxyTunnel struct {
	client, target net.Conn
}

func (f *wsProxyFixture) closeFirstTunnel(t *testing.T) {
	t.Helper()
	select {
	case tunnel := <-f.firstTunnel:
		_ = tunnel.client.Close()
		_ = tunnel.target.Close()
	default:
		t.Fatal("first CONNECT tunnel was never established")
	}
}

// This is a real TCP CONNECT forwarder; it does not terminate the target TLS.
func newWSProxyFixture(t *testing.T, secure bool, forwardAddr, authority string) *wsProxyFixture {
	t.Helper()
	authority = wsProxyFixtureAuthority(t, forwardAddr, authority)
	fixture := &wsProxyFixture{requests: make(chan *http.Request, 32), firstTunnel: make(chan wsProxyTunnel, 1)}
	var handlers sync.WaitGroup
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		if r.Method != http.MethodConnect {
			t.Errorf("proxy received %s, want CONNECT", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		connect := fixture.connects.Add(1)
		fixture.requests <- r
		// The request only selects acceptance, never the network destination.
		// Each fixture can reach exactly the listener supplied by trusted test setup.
		if r.Host != authority {
			http.Error(w, "only the configured test target is allowed", http.StatusForbidden)
			return
		}
		target, err := net.DialTimeout("tcp", forwardAddr, 2*time.Second)
		if err != nil {
			http.Error(w, "target unavailable", http.StatusBadGateway)
			return
		}
		defer target.Close()
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		if connect == 1 {
			fixture.firstTunnel <- wsProxyTunnel{client: conn, target: target}
		}
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(target, rw)
			_ = target.Close()
			close(done)
		}()
		_, _ = io.Copy(conn, target)
		_ = conn.Close()
		<-done
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	if secure {
		server.StartTLS()
	} else {
		server.Start()
	}
	fixture.server = server
	t.Cleanup(func() {
		server.Close()
		handlers.Wait()
	})
	return fixture
}

func newWSProxyTarget(t *testing.T, secure bool) (*httptest.Server, *atomic.Int32, <-chan http.Header, <-chan []byte) {
	t.Helper()
	handshakes := &atomic.Int32{}
	headers := make(chan http.Header, 32)
	frames := make(chan []byte, 32)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handshakes.Add(1)
		headers <- r.Header.Clone()
		socket, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer socket.Close()
		for {
			_ = socket.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, payload, err := socket.ReadMessage()
			if err != nil {
				return
			}
			frames <- payload
			if err := socket.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-proxy","status":"completed","output":[]}}`)); err != nil {
				return
			}
		}
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	if secure {
		server.StartTLS()
	} else {
		server.Start()
	}
	t.Cleanup(server.Close)
	return server, handshakes, headers, frames
}

func wsProxyURL(t *testing.T, endpoint, password string) string {
	t.Helper()
	u, err := url.Parse(endpoint)
	reportTestFailure(t, err != nil, func() {
		t.Fatal(err)
	})
	u.User = url.UserPassword("proxy-user", password)
	return u.String()
}

func TestWSProxyRoundTripAndAuthenticationIsolation(t *testing.T) {
	for _, scheme := range []string{"direct", "http", "https"} {
		for _, secureTarget := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/wss=%t", scheme, secureTarget), func(t *testing.T) { runWSProxyRoundTripAndAuthenticationIsolationCase(t, &scheme, &secureTarget) })
		}
	}
}

func TestWSHTTPSProxyStillVerifiesTargetCertificate(t *testing.T) {
	target, handshakes, _, _ := newWSProxyTarget(t, true)
	_, port, _ := net.SplitHostPort(target.Listener.Addr().String())
	proxy := newWSProxyFixture(t, true, target.Listener.Addr().String(), net.JoinHostPort("wrong-target.invalid", port))
	roots := x509.NewCertPool()
	roots.AddCert(proxy.server.Certificate())
	roots.AddCert(target.Certificate())
	c := New(Config{WSURL: "wss://" + net.JoinHostPort("wrong-target.invalid", port)}, egress.NewFactory(egress.Options{RootCAs: roots}))
	t.Cleanup(c.Close)
	conn, _, err := c.dialWS(context.Background(), &Request{ProxyURL: wsProxyURL(t, proxy.server.URL, "private-password")})
	if conn != nil {
		conn.Close()
		t.Fatal("target with wrong certificate was accepted")
	}
	var certErr *tls.CertificateVerificationError
	var hostnameErr x509.HostnameError
	reportTestFailure(t, !errors.As(err, &certErr) || !errors.As(err, &hostnameErr) || proxy.connects.Load() != 1 || handshakes.Load() != 0, func() {
		t.Fatalf("target verification bypassed: error=%v connects=%d handshakes=%d", err, proxy.connects.Load(), handshakes.Load())
	})
	reportTestFailure(t, strings.Contains(err.Error(), "private-password"), func() {
		t.Fatal("target TLS error contains proxy password")
	})
}

func TestWSHTTPSProxyPoolFingerprintIsolation(t *testing.T) {
	target, handshakes, _, _ := newWSProxyTarget(t, true)
	proxyA := newWSProxyFixture(t, true, target.Listener.Addr().String(), "")
	proxyB := newWSProxyFixture(t, true, target.Listener.Addr().String(), "")
	roots := x509.NewCertPool()
	roots.AddCert(target.Certificate())
	roots.AddCert(proxyA.server.Certificate())
	roots.AddCert(proxyB.server.Certificate())
	c := New(Config{WSURL: "wss" + strings.TrimPrefix(target.URL, "https"), Pool: true, ConnectTimeout: time.Second, IdleTimeout: 5 * time.Second}, egress.NewFactory(egress.Options{RootCAs: roots}))
	t.Cleanup(c.Close)
	a1 := wsProxyURL(t, proxyA.server.URL, "password-one")
	a2 := wsProxyURL(t, proxyA.server.URL, "password-two")
	b := wsProxyURL(t, proxyB.server.URL, "password-one")
	// Same session/account, switching exit and credentials, with direct mixed in.
	for _, proxyURL := range []string{a1, a1, b, b, "", "", a2, a2, a1} {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err := c.Stream(ctx, &Request{
			Transport: "websocket-cached", ProxyURL: proxyURL, SessionID: "proxy-session", PoolSessionID: "proxy-internal", AccountID: 17, ClientKeyID: 1,
			Body: []byte(`{"model":"test","input":[]}`),
		}, func(*Event) error { return nil })
		cancel() // A finished handshake/request must not close its pooled socket.
		reportTestFailure(t, err != nil, func() {
			t.Fatal(err)
		})
	}
	reportTestFailure(t, handshakes.Load() != 4 || proxyA.connects.Load() != 2 || proxyB.connects.Load() != 1 || c.PoolSize() != 4, func() {
		t.Fatalf("exit or credentials reused incorrectly: handshakes=%d proxyA=%d proxyB=%d pool=%d", handshakes.Load(), proxyA.connects.Load(), proxyB.connects.Load(), c.PoolSize())
	})
	c.pool.mu.Lock()
	defer c.pool.mu.Unlock()
	for _, proxyURL := range []string{a1, a2, b, ""} {
		key := c.requestPoolKey(&Request{ClientKeyID: 1, SessionID: "proxy-session", PoolSessionID: "proxy-internal", AccountID: 17, ProxyURL: proxyURL})
		reportTestFailure(t, c.pool.entries[key] == nil, func() {
			t.Fatal("proxy fingerprint missing from connection pool key")
		})
	}
	for key := range c.pool.entries {
		reportTestFailure(t, strings.Contains(key, "password-") || strings.Contains(key, "proxy-user") || strings.Contains(key, "https://"), func() {
			t.Fatal("raw proxy credentials exposed in pool key")
		})
	}
}

func TestWSHTTPSProxyHandshakeDeadlineAndCancellation(t *testing.T) {
	for _, phase := range []string{"target-tls", "ws-upgrade", "wss-upgrade"} {
		for _, mode := range []string{"handshake-timeout", "context-deadline", "cancel"} {
			t.Run(phase+"/"+mode, func(t *testing.T) { runWSHTTPSProxyHandshakeDeadlineAndCancellationCase(t, &phase, &mode) })
		}
	}
}

// runWSProxyRoundTripAndAuthenticationIsolationCase exercises one isolated test phase with the original shared state.
func runWSProxyRoundTripAndAuthenticationIsolationCase(t *testing.T, capturedScheme *string, capturedSecureTarget *bool) {
	t.Helper()

	target, handshakes, headers, frames := newWSProxyTarget(t, (*capturedSecureTarget))
	roots := x509.NewCertPool()
	if *capturedSecureTarget {
		roots.AddCert(target.Certificate())
	}
	var proxy *wsProxyFixture
	rawProxy := ""
	if (*capturedScheme) != "direct" {
		proxy = newWSProxyFixture(t, (*capturedScheme) == "https", target.Listener.Addr().String(), "")
		rawProxy = wsProxyURL(t, proxy.server.URL, "p@ss:word")
		if (*capturedScheme) == "https" {
			roots.AddCert(proxy.server.Certificate())
		}
	}
	c := New(Config{WSURL: "ws" + strings.TrimPrefix(target.URL, "http") + "/responses?route=proxy", ConnectTimeout: time.Second}, egress.NewFactory(egress.Options{RootCAs: roots}))
	t.Cleanup(c.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	events := 0
	res, err := c.Stream(ctx, &Request{
		ProxyURL: rawProxy, Transport: "websocket", Body: []byte(`{"model":"test","input":[]}`),
		WSHeaders: http.Header{
			"Authorization":       []string{"Bearer upstream-only"},
			"pRoXy-AuThOrIzAtIoN": []string{"Basic must-not-reach-target"},
		},
	}, func(event *Event) error {
		reportTestFailure(t, event.Type != "response.completed", func() {
			t.Errorf("unexpected event %q", event.Type)
		})
		events++
		return nil
	})
	reportTestFailure(t, err != nil || res == nil || res.Status != http.StatusSwitchingProtocols || events != 1 || handshakes.Load() != 1, func() {
		t.Fatalf("WS round trip failed: result=%+v err=%v events=%d handshakes=%d", res, err, events, handshakes.Load())
	})
	header := <-headers
	reportTestFailure(t, header.Get("Authorization") != "Bearer upstream-only" || header.Get("Proxy-Authorization") != "", func() {
		t.Fatal("upstream/proxy authorization boundaries were not preserved")
	})
	var frame map[string]any
	{
		err := json.Unmarshal(<-frames, &frame)
		reportTestFailure(t, err != nil || frame["type"] != "response.create" || frame["model"] != "test", func() {
			t.Fatalf("wrong tunneled WS frame: %v %v", frame, err)
		})
	}
	if proxy != nil {
		r := <-proxy.requests
		u, _ := url.Parse(rawProxy)
		reportTestFailure(t, r.Host != target.Listener.Addr().String() || r.Header.Get("Proxy-Authorization") != egress.BasicAuthHeader(u) || r.Header.Get("Authorization") != "", func() {
			t.Fatal("CONNECT target or authentication incorrect")
		})
		reportTestFailure(t, (*capturedScheme) == "https" && r.TLS == nil, func() {
			t.Fatal("HTTPS proxy CONNECT used plaintext")
		})
	}
}

// runWSHTTPSProxyHandshakeDeadlineAndCancellationCase exercises one isolated test phase with the original shared state.
func runWSHTTPSProxyHandshakeDeadlineAndCancellationCase(t *testing.T, capturedPhase *string, capturedMode *string) {
	t.Helper()

	started, closed := make(chan struct{}), make(chan struct{})
	roots := x509.NewCertPool()
	var targetURL string
	func() {
		verifyWSHTTPSProxyHandshakeDeadlineAndCancellation(&t, &capturedPhase, &started, &closed, &roots, &targetURL)
	}()
	target, err := url.Parse(targetURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := newWSProxyFixture(t, true, target.Host, "")
	roots.AddCert(proxy.server.Certificate())
	handshakeTimeout := 3 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	if (*capturedMode) == "handshake-timeout" {
		handshakeTimeout = 150 * time.Millisecond
	} else if (*capturedMode) == "context-deadline" {
		cancel()
		ctx, cancel = context.WithTimeout(context.Background(), 150*time.Millisecond)
	}
	defer cancel()
	c := New(Config{WSURL: targetURL, ConnectTimeout: handshakeTimeout}, egress.NewFactory(egress.Options{RootCAs: roots}))
	t.Cleanup(c.Close)
	result := make(chan error, 1)
	go func() {
		conn, _, err := c.dialWS(ctx, &Request{ProxyURL: proxy.server.URL})
		if conn != nil {
			conn.Close()
		}
		result <- err
	}()
	select {
	case <-started:
	case err := <-result:
		t.Fatalf("handshake failed before %s: %v", (*capturedPhase), err)
	case <-time.After(2 * time.Second):
		t.Fatal("handshake did not reach target")
	}
	if (*capturedMode) == "cancel" {
		cancel()
	}
	select {
	case err := <-result:
		var timeout net.Error
		if (*capturedMode) == "cancel" {
			reportTestFailure(t, !errors.Is(err, context.Canceled), func() {
				t.Fatalf("cancellation not preserved: %v", err)
			})
		} else {
			reportTestFailure(t, !errors.Is(err, context.DeadlineExceeded) && !(errors.As(err, &timeout) && timeout.Timeout()), func() {
				t.Fatalf("handshake timeout not preserved: %v", err)
			})
		}
	case <-time.After(time.Second):
		t.Fatal("handshake cancellation/deadline did not close tunnel")
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("aborted handshake leaked target connection")
	}
}

// verifyWSHTTPSProxyHandshakeDeadlineAndCancellation exercises one isolated test phase with the original shared state.
func verifyWSHTTPSProxyHandshakeDeadlineAndCancellation(capturedT **testing.T, capturedCapturedPhase **string, capturedStarted *chan struct{}, capturedClosed *chan struct{}, capturedRoots **x509.CertPool, capturedTargetURL *string) {
	(*capturedT).Helper()

	if (*(*capturedCapturedPhase)) == "target-tls" {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		reportTestFailure((*capturedT), err != nil, func() {
			(*capturedT).Fatal(err)
		})
		(*capturedT).Cleanup(func() { _ = listener.Close() })
		(*capturedTargetURL) = "wss://" + listener.Addr().String()
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			defer close((*capturedClosed))
			close((*capturedStarted))
			_, _ = io.Copy(io.Discard, conn)
		}()
	} else {
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				(*capturedT).Error(err)
				return
			}
			defer conn.Close()
			defer close((*capturedClosed))
			close((*capturedStarted))
			_, _ = io.Copy(io.Discard, conn)
		}))
		server.Config.ErrorLog = log.New(io.Discard, "", 0)
		if (*(*capturedCapturedPhase)) == "wss-upgrade" {
			server.StartTLS()
			(*capturedRoots).AddCert(server.Certificate())
		} else {
			server.Start()
		}
		(*capturedT).Cleanup(server.Close)
		(*capturedTargetURL) = "ws" + strings.TrimPrefix(server.URL, "http")
	}
}

func TestWSProxyReuseProbesOnlyPooledTunnels(t *testing.T) {
	for _, route := range []string{"proxy", "direct"} {
		t.Run(route, func(t *testing.T) {
			h := newWSProxyReuseHarness(t, route == "proxy", nil)
			h.complete(h.req, "r1")
			h.nextFrame(websocket.TextMessage, 1)

			req := *h.req
			var pings []string
			for _, turn := range []struct{ body, parent, input, response string }{
				{fallbackFullInput, "r1", "two", "r2"},
				{`{"model":"m","input":["one","answer","two","answer","three"]}`, "r2", "three", "r3"},
			} {
				req.Body = []byte(turn.body)
				h.complete(&req, turn.response)
				if h.proxy != nil {
					pings = append(pings, h.nextFrame(websocket.PingMessage, 1).ping)
				}
				assertFallbackDelta(t, h.nextFrame(websocket.TextMessage, 1).request, turn.parent, turn.input)
			}
			if h.proxy != nil && (pings[0] == "" || pings[1] == "" || pings[0] == pings[1]) {
				t.Fatalf("probes did not carry distinct nonempty payloads: %q", pings)
			}
			h.assertTraffic(1, 3)
		})
	}
}

func TestWSProxyReuseRecoversBeforeCreate(t *testing.T) {
	h := newWSProxyReuseHarness(t, true, nil)
	h.complete(h.req, "r1")
	h.nextFrame(websocket.TextMessage, 1)
	h.proxy.closeFirstTunnel(t)
	req := *h.req
	req.Body = []byte(fallbackFullInput)
	h.complete(&req, "r2")
	full := h.nextFrame(websocket.TextMessage, 2).request
	want := mustDecode(t, []byte(fallbackFullInput))
	want["type"] = "response.create"
	if !reflect.DeepEqual(full.body, want) {
		t.Fatal("replacement did not send full input")
	}
	h.assertTraffic(2, 2)
	h.assertParentUnavailable("r1")
	req.Body = []byte(`{"model":"m","input":["one","answer","two","answer","three"]}`)
	h.complete(&req, "r3")
	h.nextFrame(websocket.PingMessage, 2)
	assertFallbackDelta(t, h.nextFrame(websocket.TextMessage, 2).request, "r2", "three")
	h.assertTraffic(2, 3)
}

func TestWSProxyReuseInconclusivePong(t *testing.T) {
	for _, wrongPong := range []bool{false, true} {
		for _, changed := range []bool{false, true} {
			t.Run(fmt.Sprintf("wrong=%t/changed=%t", wrongPong, changed), func(t *testing.T) {
				h := newWSProxyReuseHarness(t, true, func(string) (string, bool) { return "wrong", wrongPong })
				h.client.cfg.ConnectTimeout = 100 * time.Millisecond
				h.complete(h.req, "r1")
				h.nextFrame(websocket.TextMessage, 1)
				req := *h.req
				req.Body = []byte(fallbackFullInput)
				if changed {
					req.Body = []byte(`{"model":"m","input":["changed","answer","two"]}`)
				}
				h.complete(&req, "r2")
				h.nextFrame(websocket.PingMessage, 1)
				if !changed {
					assertFallbackDelta(t, h.nextFrame(websocket.TextMessage, 1).request, "r1", "two")
					h.assertTraffic(1, 2)
				} else {
					full := h.nextFrame(websocket.TextMessage, 2).request.body
					if _, ok := full["previous_response_id"]; ok || !jsonEqual(full["input"], []any{"changed", "answer", "two"}) {
						t.Fatal("changed prefix was suppressed")
					}
					h.assertTraffic(2, 2)
				}
			})
		}
	}
}

func TestWSProxyReuseDoesNotReconnectExplicitParent(t *testing.T) {
	h := newWSProxyReuseHarness(t, true, nil)
	h.complete(h.req, "r1")
	h.nextFrame(websocket.TextMessage, 1)

	req := explicitRequest(t, h.req, "r1", []any{"two"})
	var err error
	req.Continuation, err = h.client.ResolveContinuation(h.ctx, req.ClientKeyID, "r1")
	if err != nil {
		t.Fatalf("seeded parent should resolve before its tunnel closes: %v", err)
	}
	h.proxy.closeFirstTunnel(t)
	h.assertStreamFailure(h.ctx, req, ErrContinuationUnavailable)
	h.assertTraffic(1, 1)
	h.assertParentUnavailable("r1")
}

func TestWSProxyReuseCancellationBeforeCreate(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := newWSProxyReuseHarness(t, true, func(ping string) (string, bool) {
		cancel() // Cancel after the Ping, before a matching Pong can authorize the write.
		return ping, true
	})
	h.client.cfg.CancelDrainTimeout = 15 * time.Second
	h.complete(h.req, "r1")
	h.nextFrame(websocket.TextMessage, 1)

	req := *h.req
	req.Body = []byte(fallbackFullInput)
	ctx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	h.assertStreamFailure(ctx, &req, context.Canceled)
	h.nextFrame(websocket.PingMessage, 1)
	h.assertTraffic(1, 1)
}

type wsProxyReuseFrame struct {
	kind    int
	request observedRequest
	ping    string
}

type wsProxyReuseHarness struct {
	t       *testing.T
	ctx     context.Context
	client  *Client
	req     *Request
	proxy   *wsProxyFixture
	frames  chan wsProxyReuseFrame
	dials   atomic.Int64
	creates atomic.Int64
	posts   atomic.Int64
}

func newWSProxyReuseHarness(t *testing.T, proxied bool, firstPong func(ping string) (payload string, send bool)) *wsProxyReuseHarness {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	h := &wsProxyReuseHarness{t: t, ctx: ctx, req: continuationRequest(1, "proxy-probe"), frames: make(chan wsProxyReuseFrame, 16)}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			h.posts.Add(1)
			http.Error(w, "unexpected SSE request", http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("Authorization"); got != h.req.WSHeaders.Get("Authorization") {
			t.Errorf("upgrade used wrong account authorization: %q", got)
		}
		connection := h.dials.Add(1)
		socket, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer socket.Close()
		socket.SetPingHandler(func(ping string) error {
			h.frames <- wsProxyReuseFrame{kind: websocket.PingMessage, request: observedRequest{connection: connection}, ping: ping}
			if connection == 1 && firstPong != nil {
				pong, send := firstPong(ping)
				if !send {
					return nil
				}
				ping = pong
			}
			return socket.WriteControl(websocket.PongMessage, []byte(ping), time.Now().Add(time.Second))
		})
		for {
			var body map[string]any
			if socket.ReadJSON(&body) != nil {
				return
			}
			create := h.creates.Add(1)
			h.frames <- wsProxyReuseFrame{kind: websocket.TextMessage, request: observedRequest{connection: connection, body: body}}
			if socket.WriteJSON(fallbackWireTerminal(fmt.Sprintf("r%d", create), create*10)) != nil {
				return
			}
		}
	}))
	t.Cleanup(target.Close)
	if proxied {
		h.proxy = newWSProxyFixture(t, false, target.Listener.Addr().String(), "")
		h.req.ProxyURL = wsProxyURL(t, h.proxy.server.URL, "proxy-probe-password")
	}
	h.client = New(Config{
		WSURL: "ws" + strings.TrimPrefix(target.URL, "http"), SSEURL: target.URL,
		Pool: true, ConnectTimeout: 3 * time.Second, IdleTimeout: 15 * time.Second,
	}, egress.NewFactory(egress.Options{}))
	t.Cleanup(h.client.Close)
	return h
}

func (h *wsProxyReuseHarness) nextFrame(kind int, connection int64) wsProxyReuseFrame {
	h.t.Helper()
	select {
	case frame := <-h.frames:
		if frame.kind != kind || frame.request.connection != connection {
			h.t.Fatalf("received kind=%d on socket %d, want kind=%d on socket %d", frame.kind, frame.request.connection, kind, connection)
		}
		return frame
	default:
		h.t.Fatalf("missing wire frame kind=%d on socket %d", kind, connection)
		return wsProxyReuseFrame{}
	}
}

func (h *wsProxyReuseHarness) assertTraffic(dials, creates int64) {
	h.t.Helper()
	if h.dials.Load() != dials || h.creates.Load() != creates || h.posts.Load() != 0 {
		h.t.Fatalf("traffic dials/creates/SSE=%d/%d/%d, want %d/%d/0", h.dials.Load(), h.creates.Load(), h.posts.Load(), dials, creates)
	}
	if h.proxy != nil {
		if got := h.proxy.connects.Load(); int64(got) != dials {
			h.t.Fatalf("CONNECT count=%d, want %d", got, dials)
		}
		proxyURL, _ := url.Parse(h.req.ProxyURL)
		for len(h.proxy.requests) != 0 {
			if req := <-h.proxy.requests; req.Header.Get("Proxy-Authorization") != egress.BasicAuthHeader(proxyURL) {
				h.t.Fatal("CONNECT did not preserve proxy authentication")
			}
		}
	}
	select {
	case extra := <-h.frames:
		h.t.Fatalf("unexpected extra wire frame: %+v", extra)
	default:
	}
}

func (h *wsProxyReuseHarness) complete(req *Request, responseID string) {
	h.t.Helper()
	result, err, events, sink := h.stream(h.ctx, req)
	if err != nil || result == nil || result.Transport != "websocket" || result.FallbackFrom != "" {
		h.t.Fatalf("stream result=%+v err=%v, want WebSocket completion", result, err)
	}
	if !reflect.DeepEqual(events, []string{EventResponseCompleted}) ||
		!reflect.DeepEqual(sink.ids, []string{responseID}) || len(sink.usage) != 1 || !sink.usage[0].HasUsage {
		h.t.Fatalf("intermediate attempt affected business delivery: events=%v IDs=%v usage=%+v", events, sink.ids, sink.usage)
	}
	h.assertCapturedCreates(sink, 1)
}

func (h *wsProxyReuseHarness) assertStreamFailure(ctx context.Context, req *Request, cause error) {
	h.t.Helper()
	_, err, events, sink := h.stream(ctx, req)
	if !errors.Is(err, cause) || len(events) != 0 || len(sink.ids) != 0 || len(sink.usage) != 0 {
		h.t.Fatalf("stream error=%v, want %v with no business delivery; events=%v IDs=%v usage=%+v", err, cause, events, sink.ids, sink.usage)
	}
	h.assertCapturedCreates(sink, 0)
}

func (h *wsProxyReuseHarness) stream(ctx context.Context, req *Request) (*StreamResult, error, []string, *fallbackWireSink) {
	copyReq := *req
	sink := &fallbackWireSink{}
	copyReq.Sink = sink
	var events []string
	result, err := h.client.Stream(ctx, &copyReq, func(event *Event) error {
		events = append(events, event.Type)
		return nil
	})
	return result, err, events, sink
}

func (h *wsProxyReuseHarness) assertCapturedCreates(sink *fallbackWireSink, want int) {
	h.t.Helper()
	var got int
	for _, frame := range sink.frames {
		if frame.dir == "out" && frame.eventType == "response.create" {
			got++
		}
	}
	if got != want {
		h.t.Fatalf("captured %d outgoing response.create frames, want %d", got, want)
	}
}

func (h *wsProxyReuseHarness) assertParentUnavailable(id string) {
	h.t.Helper()
	if _, err := h.client.ResolveContinuation(h.ctx, h.req.ClientKeyID, id); !errors.Is(err, ErrContinuationUnavailable) {
		h.t.Fatalf("obsolete parent %q remains resolvable: %v", id, err)
	}
}

// Rejected destinations must never reach the fixture's TCP forwarding path.
func TestWSProxyFixtureRejectsUnconfiguredTargets(t *testing.T) {
	targetServer, _, _, _ := newWSProxyTarget(t, false)
	fixture := newWSProxyFixture(t, false, targetServer.Listener.Addr().String(), "")
	for _, target := range []string{"192.0.2.1:80", "example.invalid:80", "[2001:db8::1]:80", "localhost:80", "invalid-address", "127.0.0.1:1", "[::1]:1"} {
		t.Run(target, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodConnect, fixture.server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = target
			response, err := fixture.server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "only the configured test target is allowed") {
				t.Fatalf("unsafe CONNECT target %q: status=%d body=%s", target, response.StatusCode, body)
			}
		})
	}
}

// wsProxyFixtureAuthority validates the sole network destination at fixture setup.
func wsProxyFixtureAuthority(t *testing.T, forwardAddr, authority string) string {
	t.Helper()
	targetAddr, err := netip.ParseAddrPort(forwardAddr)
	if err != nil || !targetAddr.Addr().IsLoopback() || targetAddr.Port() == 0 {
		t.Fatal("proxy fixture requires a configured loopback test listener")
	}
	if authority == "" {
		authority = forwardAddr
	}
	return authority
}
