package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"pi-gateway/internal/piwire"
	"pi-gateway/internal/session"

	"github.com/gorilla/websocket"
)

const maxWSFrameBytes = 4 << 20

// ErrWSFrameTooLarge identifies an upstream WebSocket frame over the configured limit.
var ErrWSFrameTooLarge = errors.New("upstream: websocket frame exceeds size limit")

// WSFrameTooLargeError reports the configured WebSocket frame limit.
type WSFrameTooLargeError struct{ Limit int }

func (e *WSFrameTooLargeError) Error() string {
	return fmt.Sprintf("upstream: websocket frame exceeds size limit (%d bytes)", e.Limit)
}
func (e *WSFrameTooLargeError) Unwrap() error { return ErrWSFrameTooLarge }

// buildWSFrame creates an API Responses WebSocket request without mutating the
// HTTP body. Streaming is implicit on this transport. SIWC uses one implicit
// lane per connection and rejects stream_id; the pool already serializes turns.
func buildWSFrame(body []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return []byte(`{"type":"response.create"}`), nil
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("upstream: request body is not a JSON object")
	}
	if !json.Valid(trimmed) {
		return nil, fmt.Errorf("upstream: request body is not valid JSON")
	}

	// Decode values as raw JSON to preserve nested key order, number precision,
	// and extension fields. OrderedMap keeps the remaining top-level key order.
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	if _, err := decoder.Token(); err != nil {
		return nil, fmt.Errorf("upstream: decode websocket request: %w", err)
	}
	frame := piwire.NewOrderedMap().Set("type", "response.create")
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("upstream: decode websocket request key: %w", err)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, fmt.Errorf("upstream: decode websocket request value: %w", err)
		}
		name := key.(string) // A validated JSON object's keys are strings.
		switch name {
		case "stream", "stream_options", "stream_id", "background", "type":
			// The envelope type belongs to the transport, not client extensions.
		default:
			frame.Set(name, value)
		}
	}
	return frame.MarshalJSON()
}

// streamWS keeps one pool lease while replacing an unusable socket or recovering
// an explicitly rejected automatic delta. Ambiguous failures are not replayed.
func (c *Client) streamWS(ctx context.Context, req *Request, onEvent func(*Event) error, usePool bool) (*StreamResult, error) {
	control, _ := ctx.Value(responseControlKey{}).(*ResponseControl)
	if control != nil {
		defer func() { control.clear(); control.flush(req.Sink) }()
	}
	fullFrame, err := buildWSFrame(req.Body)
	if err != nil {
		return nil, err
	}

	key := ""
	if usePool && c.cfg.Pool {
		key = c.requestPoolKey(req)
	}
	req.wsDiagnostic = c.newWSSessionDiagnostic(req, key)

	explicit := req.PreviousResponseID != ""
	if explicit {
		r := req.Continuation
		if !c.validWSContinuation(req, r) {
			c.observeWSSession(req, "prepare_failed", "continuation_unavailable", slog.LevelDebug)
			return nil, continuationMismatch()
		}
		key = r.SessionID // trusted opaque original pool scope, not this downstream's ID
		req.wsDiagnostic.PoolScopeSource = "continuation_record"
	}
	req.wsDiagnostic.PoolKeyFP = diagnosticFingerprint("ws-pool-key", key)
	// Observe the attempt before dialing so rejected upgrades retain their URL
	// and headers. The request body is observed only once a socket is acquired.
	if req.Sink != nil {
		req.Sink.OnRequestHeaders(c.cfg.WSURL, req.WSHeaders)
	}
	conn, reused, result, err := c.acquireWSConnection(ctx, req, key, explicit)
	if err != nil {
		c.observeWSFailure(req, "prepare_failed", err)
		return result, err
	}

	exchange := wsExchange{client: c, request: req, onEvent: onEvent, connection: conn, key: key,
		usePool: usePool, explicit: explicit, result: result, control: control, keep: true}
	frame := exchange.prepareFrame(fullFrame, reused)
	defer func() { c.releaseWSConnection(ctx, key, exchange.connection, exchange.keep) }()
	result, err = exchange.run(ctx, frame, reused && req.ProxyURL != "")
	var probeFailed *wsReuseProbeError
	var rejected *wsContinuationRejection
	var reason string
	switch {
	case errors.As(err, &probeFailed):
		if sendErr := cancelDrainSendError(ctx); sendErr != nil {
			return result, sendErr
		}
		if explicit {
			return result, &ContinuationError{Cause: probeFailed}
		}
		reason = "reuse_probe_failed"
		c.observeWSSession(req, "reconnect", reason, slog.LevelWarn)
	case errors.As(err, &rejected):
		if sendErr := cancelDrainSendError(ctx); sendErr != nil {
			return result, sendErr
		}
		reason = "continuation_rejected"
		exchange.observeFullFallback(rejected)
	default:
		return result, err
	}
	if err := exchange.reconnect(ctx, reason); err != nil {
		c.observeWSFailure(req, "prepare_failed", err)
		return exchange.result, err
	}
	// The original body contains the complete history. The replacement must not
	// send a delta tied to the old socket, or attempt another recovery.
	exchange.automaticDelta = false
	return exchange.run(ctx, fullFrame, false)
}

// run owns the watcher for one socket, while streamWS retains the pool lease.
// Join this watcher before replacing its connection or returning it to the pool.
func (x *wsExchange) run(ctx context.Context, frame []byte, probe bool) (*StreamResult, error) {
	conn := x.connection
	conn.socket.SetReadLimit(maxWSFrameBytes)
	watchDone := make(chan struct{})
	watchExited := make(chan struct{})
	ageTimer := time.NewTimer(time.Until(conn.createdAt.Add(x.client.pool.maxAge)))
	defer ageTimer.Stop()
	go func() {
		defer close(watchExited)
		select {
		case <-ctx.Done():
			conn.markDead()
			_ = conn.socket.Close()
		case <-ageTimer.C:
			conn.markDead()
			_ = conn.socket.Close()
		case <-watchDone:
		}
	}()
	defer func() {
		if x.control != nil {
			x.control.clear()
		}
		if cancelDrainAbandoned(ctx) {
			x.keep = false
			conn.markDead()
		}
		close(watchDone)
		<-watchExited // Never let a previous request's watcher close a reused socket.
	}()

	var first *wsRead
	if probe {
		var err error
		first, err = x.probeAndSend(ctx, frame)
		if err != nil {
			var probeErr *wsReuseProbeError
			if errors.As(err, &probeErr) {
				x.keep = false
				conn.markDead()
				x.client.observeWSFailure(x.request, "probe_failed", err)
			}
			return x.result, err
		}
	} else if err := x.send(ctx, frame); err != nil {
		return x.result, err
	}
	return x.readLoop(ctx, first)
}

func (x *wsExchange) send(ctx context.Context, frame []byte) error {
	if err := x.writeRequest(ctx, frame); err != nil {
		x.client.observeWSFailure(x.request, "write_failed", err)
		return err
	}
	x.client.observeWSSession(x.request, "sent", x.request.wsDiagnostic.Reason, slog.LevelDebug)
	return nil
}

type wsRead struct {
	messageType int
	payload     []byte
	err         error
}

type wsReuseProbeError struct{ cause error }

func (e *wsReuseProbeError) Error() string {
	return "upstream: websocket reuse probe: " + e.cause.Error()
}
func (e *wsReuseProbeError) Unwrap() error { return e.cause }

// While probing there is exactly one socket reader. Do not set a short read
// deadline: Gorilla cannot recover from a read timeout even on a live socket.
// A confirmed read/write failure before create remains safely reconnectable.
func (x *wsExchange) probeAndSend(ctx context.Context, frame []byte) (*wsRead, error) {
	conn := x.connection.socket
	if err := cancelDrainSendError(ctx); err != nil {
		return nil, err
	}
	wait := min(2*time.Second, x.client.cfg.ConnectTimeout)
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return nil, &wsReuseProbeError{cause: err}
	}
	payload := newConnectionID()
	if err := conn.WriteControl(websocket.PingMessage, []byte(payload), time.Now().Add(wait)); err != nil {
		return nil, &wsReuseProbeError{cause: err}
	}

	pong := make(chan struct{}, 1)
	prev := conn.PongHandler()
	conn.SetPongHandler(func(v string) error {
		if v != payload {
			return prev(v)
		}
		select {
		case pong <- struct{}{}:
		default:
		}
		return nil
	})
	first := make(chan wsRead, 1)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		mt, data, err := conn.ReadMessage()
		first <- wsRead{mt, data, err}
	}()
	received := false
	defer func() {
		if !received {
			x.keep = false
			x.connection.markDead()
			_ = conn.Close() // Release the sole reader on every early return.
		}
		<-joined
		conn.SetPongHandler(prev)
	}()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	preCreateError := func(r wsRead) error {
		if r.err == nil {
			r.err = errors.New("unexpected data before response.create")
		}
		return &wsReuseProbeError{cause: r.err}
	}
	select {
	case r := <-first:
		received = true
		return nil, preCreateError(r)
	case <-pong:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		if !x.automaticDelta {
			return nil, &wsReuseProbeError{cause: context.DeadlineExceeded}
		}
		// No Pong is inconclusive. An exact, connection-bound automatic
		// delta can be sent once on this socket; never replay on an
		// ambiguous write/read failure. No history is sent on a new socket.
		x.client.observeWSSession(x.request, "probe_inconclusive", "pong_timeout", slog.LevelDebug)
	}
	select {
	case r := <-first:
		received = true
		return nil, preCreateError(r)
	default:
	}
	if x.connection.isDead() {
		return nil, &wsReuseProbeError{cause: net.ErrClosed}
	}
	if err := x.send(ctx, frame); err != nil {
		return nil, err
	}
	// The first response timeout starts after writing even on slow uploads.
	idle := time.NewTimer(x.client.cfg.IdleTimeout)
	defer idle.Stop()
	select {
	case r := <-first:
		received = true
		return &r, nil
	case <-idle.C:
		return &wsRead{err: context.DeadlineExceeded}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// dialWS opens a WebSocket connection with the Pi handshake headers, honouring the
// account's egress proxy.
func (c *Client) dialWS(ctx context.Context, req *Request) (*websocket.Conn, *http.Response, error) {
	dialCfg, err := c.factory.WSDialConfig(req.ProxyURL)
	if err != nil {
		return nil, nil, err
	}

	// Own the whole handshake context: Gorilla's deadline does not interrupt
	// explicit cancellation while reading the HTTP upgrade response.
	ctx, cancel := context.WithTimeout(ctx, c.cfg.ConnectTimeout)
	defer cancel()
	dialer := *websocket.DefaultDialer
	dialer.HandshakeTimeout = 0
	// undici (Node's WebSocket, used by Pi) does not offer permessage-deflate, so
	// neither do we; sending the extension would be an immediate fingerprint
	// difference.
	dialer.EnableCompression = false
	dialer.ReadBufferSize = 64 * 1024
	dialer.WriteBufferSize = 64 * 1024
	dialer.Proxy = dialCfg.Proxy
	dialer.TLSClientConfig = dialCfg.TLSClientConfig
	var stop func() bool
	closed := make(chan struct{})
	dialer.NetDialContext = func(dialCtx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialCfg.NetDialContext(dialCtx, network, addr)
		if err != nil {
			return nil, err
		}
		stop = context.AfterFunc(ctx, func() {
			_ = conn.Close()
			close(closed)
		})
		return conn, nil
	}

	header := wsHandshakeHeaders(req.WSHeaders)

	conn, resp, err := dialer.DialContext(ctx, c.cfg.WSURL, header)
	if stop != nil && !stop() {
		<-closed // A canceled handshake must not race with pool registration.
	}
	if ctx.Err() != nil {
		closeWSHandshake(conn, resp)
		return nil, nil, fmt.Errorf("upstream: websocket handshake failed: %w", ctx.Err())
	}
	if resp != nil && req.Sink != nil {
		// Preserve observation order: headers first, then a rejected handshake
		// body, just as for the HTTP/SSE path.
		req.Sink.OnResponseHeaders(resp.StatusCode, resp.Header)
	}
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			return nil, resp, rejectedWSHandshake(resp, req.Sink)
		}
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, nil, fmt.Errorf("upstream: websocket handshake failed: %w", err)
	}
	return conn, resp, nil
}

// PoolSize exposes the pooled connection count for the admin UI.
func (c *Client) PoolSize() int { return c.pool.Size() }

// wsExchange owns the mutable state for exactly one response.create exchange.
type wsExchange struct {
	client                           *Client
	request                          *Request
	onEvent                          func(*Event) error
	connection                       *wsConn
	key                              string
	usePool, explicit, keep, emitted bool
	automaticDelta                   bool
	result                           *StreamResult
	control                          *ResponseControl
}

func (x *wsExchange) readLoop(ctx context.Context, first *wsRead) (*StreamResult, error) {
	idle := x.client.cfg.IdleTimeout
	for {
		if err := ctx.Err(); err != nil {
			x.keep = false
			x.client.observeWSFailure(x.request, "read_failed", err)
			return x.result, err
		}
		var messageType int
		var payload []byte
		var err error
		if first != nil {
			messageType, payload, err = first.messageType, first.payload, first.err
			first = nil
		} else {
			_ = x.connection.socket.SetReadDeadline(time.Now().Add(idle))
			messageType, payload, err = x.connection.socket.ReadMessage()
		}
		if x.control != nil {
			x.control.flush(x.request.Sink)
		}
		if err != nil {
			readErr := x.readError(ctx, err, idle)
			x.client.observeWSFailure(x.request, "read_failed", readErr)
			return x.result, readErr
		}

		var decoded map[string]any
		if err := json.Unmarshal(payload, &decoded); err != nil {
			x.connection.markDead()
			x.client.observeWSSession(x.request, "read_failed", "invalid_json", slog.LevelWarn)
			return x.result, &transportError{
				err:           fmt.Errorf("upstream: invalid websocket JSON: %w", err),
				eventsEmitted: x.emitted,
				transport:     "websocket",
			}
		}
		eventType, _ := decoded["type"].(string)
		event := &Event{Type: eventType, Raw: payload, Data: decoded, At: time.Now()}
		done, err := x.processEvent(ctx, event, messageType)
		if done || err != nil {
			return x.result, err
		}
	}
}

func (x *wsExchange) processEvent(ctx context.Context, event *Event, messageType int) (bool, error) {
	decoded := event.Data
	failure := FailureFromEvent(event)
	if x.canRecoverContinuation(ctx, event, failure) {
		return false, x.rejectContinuation(ctx, event, failure)
	}
	deliveryEvent := failureEventForDelivery(event, failure)
	responseID := ExtractResponseID(decoded)
	x.observeEvent(ctx, event, failure, responseID, messageType)
	ready := x.readyToCommit(ctx, event, failure, responseID)
	var record *session.Record
	var output []any
	if ready {
		if x.usePool && !x.explicit && x.client.cfg.Pool {
			// Capture original output before delivery can restore or replace event.Data.
			output = responseItemsFromTerminal(event.Raw)
		}
		record = x.client.completedRecord(x.request, x.connection, x.key, responseID)
		// Bound the shared write before terminal delivery. A late shared record
		// alone can never pass the live socket's post-callback ready check.
		x.client.commitShared(cancelDrainDeliveryContext(ctx), record)
	}
	if err := x.deliverEvent(ctx, deliveryEvent, failure); err != nil {
		return false, err
	}
	x.emitted = true
	done := IsTerminal(event.Type)
	if done {
		x.finishTerminal(ctx, ready, responseID, output, record)
	}
	return done, nil
}

func (x *wsExchange) readError(ctx context.Context, err error, idle time.Duration) error {
	x.connection.markDead()
	if errors.Is(err, websocket.ErrReadLimit) {
		return &transportError{
			err:           &WSFrameTooLargeError{Limit: maxWSFrameBytes},
			eventsEmitted: x.emitted,
			transport:     "websocket",
		}
	}
	if ctx.Err() != nil {
		x.keep = false
		return ctx.Err()
	}
	if time.Since(x.connection.createdAt) >= x.client.pool.maxAge {
		return &transportError{err: ErrWSMaxAge, eventsEmitted: x.emitted, transport: "websocket"}
	}
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return &transportError{
			err:           &IdleTimeoutError{Timeout: idle},
			eventsEmitted: x.emitted,
			transport:     "websocket",
		}
	}
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		if x.request.Sink != nil {
			x.request.Sink.OnFrame("in", "ws_close", fmt.Sprintf("%d", closeErr.Code), []byte(closeErr.Text), nil)
		}
		return &transportError{
			err:           fmt.Errorf("upstream: websocket stream truncated before a terminal event: %w", closeErr),
			eventsEmitted: x.emitted,
			transport:     "websocket",
		}
	}
	return &transportError{
		err:           fmt.Errorf("upstream: websocket stream truncated before a terminal event: %w", err),
		eventsEmitted: x.emitted,
		transport:     "websocket",
	}
}

func (x *wsExchange) observeEvent(ctx context.Context, event *Event, failure error, responseID string, messageType int) {
	if x.control != nil {
		if IsTerminal(event.Type) || failure != nil || cancelDrainAbandoned(ctx) {
			x.control.clear()
			x.control.flush(x.request.Sink)
		} else if responseID != "" {
			x.control.bind(x.connection, responseID)
		}
	}
	if x.request.Sink != nil {
		kind := "ws_frame"
		if messageType == websocket.BinaryMessage {
			kind = "ws_binary"
		}
		x.request.Sink.OnFrame("in", kind, event.Type, event.Raw, event.Data)
		if responseID != "" {
			x.request.Sink.OnResponseID(responseID)
		}
		if IsTerminal(event.Type) {
			x.request.Sink.OnUsage(ExtractUsage(event.Data))
		}
	}
}

func (x *wsExchange) finishTerminal(ctx context.Context, ready bool, responseID string, output []any, record *session.Record) {
	if ready && ctx.Err() == nil && !cancelDrainAbandoned(ctx) && !x.connection.isDead() {
		// Only a successfully delivered terminal may advance local readiness.
		x.connection.lastResponseID = responseID
		baseline, size, reason := x.terminalBaseline(responseID, output)
		retention := x.client.pool.setBaselineWithReason(x.key, x.connection, baseline, size, record)
		if baseline != nil {
			reason = retention
		}
		x.client.observeWSSession(x.request, "baseline", reason, slog.LevelDebug)
	} else {
		// incomplete/done-with-failed-status must never retain a ready parent.
		x.keep = false
		x.connection.markDead()
		x.client.observeWSSession(x.request, "baseline", "terminal_not_ready", slog.LevelDebug)
	}
}

func (x *wsExchange) terminalBaseline(responseID string, output []any) (*wsContinuation, int64, string) {
	// Explicit input is already a delta, not a full-history baseline. An unknown
	// output must never become an empty baseline and cause assistant items to replay.
	switch {
	case !x.usePool:
		return nil, 0, "mode_unpooled"
	case x.explicit:
		return nil, 0, "explicit_parent"
	case !x.client.cfg.Pool:
		return nil, 0, "pool_disabled"
	}
	if output == nil {
		return nil, 0, "unknown_output"
	}
	exceptInput, input, ok := bodyExceptInput(x.request.Body)
	if !ok {
		return nil, 0, "invalid_body"
	}
	baseline := &wsContinuation{bodyExceptInput: exceptInput, lastInput: input,
		lastResponseItems: output, lastResponseID: responseID, codexBridge: x.request.CodexBridge}
	return baseline, baseline.size(), "retained"
}

func (c *Client) acquireWSConnection(ctx context.Context, req *Request, key string, explicit bool) (*wsConn, bool, *StreamResult, error) {
	conn, acquireErr := c.pool.acquire(ctx, key)
	if acquireErr != nil {
		return nil, false, nil, acquireErr
	}
	result := &StreamResult{Transport: "websocket"}

	// A waiter may acquire the lane after another request advanced its parent.
	// Never dial a replacement for an explicit connection-local continuation.
	if explicit && (conn == nil || conn.id != req.Continuation.ConnectionID || !c.pool.matches(req.Continuation)) {
		if conn != nil {
			c.pool.put(key, conn)
		} else {
			c.pool.release(key)
		}
		return nil, false, result, continuationMismatch()
	}
	reused := conn != nil
	if conn == nil {
		fresh, resp, err := c.dialWS(ctx, req)
		if resp != nil {
			result.Status = resp.StatusCode
		}
		if err != nil {
			c.pool.release(key)
			return nil, false, result, &transportError{err: err, transport: "websocket", requestNotSent: true}
		}
		conn = newWSConnection(req, fresh)
		if !c.pool.register(key, conn) {
			c.pool.discard(key, conn)
			return nil, false, nil, fmt.Errorf("upstream: pool closed")
		}
	}

	return conn, reused, result, nil
}

func newWSConnection(req *Request, socket *websocket.Conn) *wsConn {
	conn := &wsConn{socket: socket, id: newConnectionID(), createdAt: time.Now(), busy: true}
	if req.wsDiagnostic != nil {
		req.wsDiagnostic.ConnectionID = conn.id
		conn.diagnostic = *req.wsDiagnostic
	}
	return conn
}

func (c *Client) continuedWSFrame(req *Request, conn *wsConn, key string, frame []byte) ([]byte, bool, string) {
	deltaBody, reason := buildDeltaBodyWithReason(req.Body, conn.continuation, req.CodexBridge)
	if reason == "matched" {
		if deltaFrame, err := buildWSFrame(deltaBody); err == nil {
			return deltaFrame, true, reason
		}
		reason = "frame_build_failed"
	}
	c.pool.setBaseline(key, conn, nil, 0, nil)
	return frame, false, reason
}

func (x *wsExchange) prepareFrame(frame []byte, reused bool) []byte {
	d := x.request.wsDiagnostic
	d.ConnectionID, d.ConnectionReused = x.connection.id, reused
	switch {
	case x.explicit:
		d.ContinuationMode, d.Reason = "explicit_parent", "explicit_parent"
	case !x.usePool:
		d.Reason = "mode_unpooled"
	case !x.client.cfg.Pool:
		d.Reason = "pool_disabled"
	case !reused:
		d.Reason = "no_entry"
	case x.connection.continuation == nil:
		d.Reason = "no_baseline"
	default:
		frame, x.automaticDelta, d.Reason = x.client.continuedWSFrame(x.request, x.connection, x.key, frame)
		if x.automaticDelta {
			d.ContinuationMode = "automatic_delta"
		}
	}
	x.client.pool.setDiagnostic(x.key, x.connection, d)
	return frame
}

func (x *wsExchange) deliverEvent(ctx context.Context, deliveryEvent *Event, failure error) error {
	if err := ctx.Err(); err != nil {
		x.keep = false
		return err
	}
	if x.connection.isDead() {
		x.keep = false
		return &transportError{err: ErrWSMaxAge, eventsEmitted: x.emitted, transport: "websocket"}
	}
	if err := x.onEvent(deliveryEvent); err != nil {
		// A callback error may follow a partial downstream write, so it always
		// prevents transparent retry.
		x.emitted = true
		x.keep = false
		return &transportError{err: err, eventsEmitted: x.emitted, transport: "websocket"}
	}
	if failure != nil {
		// This failure reached the callback, so retry is no longer safe.
		x.emitted = true
		// A logical failure poisons the conversation state on this socket.
		x.connection.continuation = nil
		x.connection.markDead()
		x.keep = false
		return &transportError{err: failure, eventsEmitted: x.emitted, transport: "websocket"}
	}
	return nil
}

func rejectedWSHandshake(resp *http.Response, sink Sink) error {
	payload, truncated := readErrorBody(resp)
	if resp.ContentLength < 0 && len(payload) == 1024 && (resp.Header.Get("Content-Encoding") == "" || strings.EqualFold(resp.Header.Get("Content-Encoding"), "identity")) {
		// Gorilla retains at most 1024 handshake bytes. With chunked
		// responses at that boundary completeness cannot be established.
		truncated = true
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	observeErrorBody(sink, payload, truncated)
	var data map[string]any
	_ = jsonUnmarshalBytes(payload, &data)
	code, _ := extractErrorFields(data)
	if code == "" {
		code = fmt.Sprintf("http_%d", resp.StatusCode)
	}
	return &FailureError{
		Status:    resp.StatusCode,
		Code:      code,
		RequestID: resp.Header.Get("x-request-id"),
		Message:   formatUpstreamError(resp.StatusCode, payload),
		Payload:   payload,
	}
}

func (c *Client) validWSContinuation(req *Request, r *session.Record) bool {
	return c.cfg.Pool && c.validRecord(r, req.ClientKeyID, req.PreviousResponseID) && r.AccountID == req.AccountID && r.IdentityHash == c.identityHash(req) && r.CodexBridge == req.CodexBridge && c.pool.matches(r)
}

func (x *wsExchange) readyToCommit(ctx context.Context, event *Event, failure error, responseID string) bool {
	return failure == nil && (successfulTerminal(event) || interruptedTerminal(event)) && responseID != "" && ctx.Err() == nil && !cancelDrainAbandoned(ctx) && !x.connection.isDead()
}

func wsHandshakeHeaders(source http.Header) http.Header {
	header := http.Header{}
	for name, values := range source {
		if strings.EqualFold(name, "Proxy-Authorization") {
			continue // Proxy credentials belong only to CONNECT, never the target.
		}
		for _, v := range values {
			header.Add(name, v)
		}
	}

	return header
}

func closeWSHandshake(conn *websocket.Conn, resp *http.Response) {
	if conn != nil {
		_ = conn.Close()
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
}

func (c *Client) releaseWSConnection(ctx context.Context, key string, conn *wsConn, keep bool) {
	if ctx.Err() != nil {
		keep = false
	}
	if keep && key != "" && !conn.isDead() {
		c.pool.put(key, conn)
		return
	}
	c.pool.discard(key, conn)
}

// WSRequestWriteError means that sending response.create failed and delivery is uncertain.
type WSRequestWriteError struct{ Cause error }

func (e *WSRequestWriteError) Error() string { return "upstream: ws send: " + e.Cause.Error() }
func (e *WSRequestWriteError) Unwrap() error { return e.Cause }

func (x *wsExchange) writeRequest(ctx context.Context, frame []byte) error {
	conn := x.connection
	if err := conn.socket.SetWriteDeadline(time.Now().Add(StreamWriteTimeout)); err != nil {
		conn.markDead()
		return &transportError{err: fmt.Errorf("upstream: ws write deadline: %w", err), transport: "websocket", requestNotSent: true}
	}
	if err := beginWSDrainSend(ctx); err != nil {
		return &transportError{err: err, transport: "websocket", requestNotSent: true}
	}
	// Record the actual response.create attempt only after cancellation has
	// been checked at the send boundary.
	x.client.observeWSSession(x.request, "prepared", x.request.wsDiagnostic.Reason, slog.LevelDebug)
	x.client.observeWSRequest(x.request, frame)
	// A failed write can still have sent some or all of response.create. From this
	// point on, requestNotSent must remain false, regardless of observed events.
	if err := conn.socket.WriteMessage(websocket.TextMessage, frame); err != nil {
		conn.markDead()
		return &transportError{err: &WSRequestWriteError{Cause: err}, transport: "websocket"}
	}

	return nil
}

func (c *Client) observeWSRequest(req *Request, frame []byte) {
	if req.Sink != nil {
		req.Sink.OnRequestBody(frame, false)
		req.Sink.OnFrame("out", "ws_frame", "response.create", frame, nil)
	}
}
