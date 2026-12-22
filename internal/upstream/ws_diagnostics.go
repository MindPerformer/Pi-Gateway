package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"

	"pi-gateway/internal/session"

	"github.com/gorilla/websocket"
)

// wsSessionDiagnostic contains only bounded decisions and opaque correlation
// metadata. SessionScopeFP describes the incoming scope; PoolKeyFP describes the
// effective lane, which may instead come from a trusted explicit parent record.
type wsSessionDiagnostic struct {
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
	InstanceID       string `json:"instance_id"`
	SessionSource    string `json:"session_source"`
	ClientTransport  string `json:"client_transport"`
	SessionScopeFP   string `json:"session_scope_fp"`
	IdentityFP       string `json:"identity_fp"`
	PoolKeyFP        string `json:"pool_key_fp"`
	PoolScopeSource  string `json:"pool_scope_source"`
	ConnectionID     string `json:"connection_id"`
	HistoryDecision  string `json:"history_decision,omitempty"`
	ErrorCode        string `json:"error_code,omitempty"`
	CloseCode        int    `json:"close_code,omitempty"`
	HTTPStatus       int    `json:"http_status,omitempty"`
}

func (c *Client) newWSSessionDiagnostic(req *Request, key string) *wsSessionDiagnostic {
	mode := strings.ToLower(strings.TrimSpace(req.Transport))
	if mode == "" {
		mode = "auto"
	}
	d := &wsSessionDiagnostic{
		RequestedMode:   diagnosticEnum(mode, "sse", "websocket", "websocket-cached", "auto"),
		TransportSource: diagnosticEnum(req.TransportSource, "account", "api_key", "global", "compaction"),
		WireTransport:   "websocket", Attempt: 1, ContinuationMode: "full",
		RequestID: req.RequestID, AccountID: req.AccountID, ClientKeyID: req.ClientKeyID, InstanceID: c.instanceID,
		SessionSource:   diagnosticEnum(req.SessionSource, "prompt_cache_key", "session-id", "session_id", "x-session-id", "x-client-request-id", "downstream_websocket", "generated"),
		ClientTransport: diagnosticEnum(req.ClientTransport, "sse", "ws", "http", "websocket"),
		SessionScopeFP:  diagnosticFingerprint("ws-session-scope", req.PoolSessionID),
		IdentityFP:      diagnosticFingerprint("ws-identity", c.identityHash(req)),
		PoolKeyFP:       diagnosticFingerprint("ws-pool-key", key), PoolScopeSource: "request_scope",
	}
	if req.PreviousResponseID != "" {
		d.ContinuationMode = "explicit_parent"
	}
	return d
}

func diagnosticEnum(value string, allowed ...string) string {
	for _, candidate := range allowed {
		if value == candidate {
			return value
		}
	}
	return "unknown"
}

func diagnosticFingerprint(domain, value string) string {
	if value == "" {
		return ""
	}
	return session.Fingerprint(domain, value)[:16]
}

func (d wsSessionDiagnostic) attrs() []slog.Attr {
	return []slog.Attr{
		slog.String("requested_mode", d.RequestedMode), slog.String("transport_source", d.TransportSource),
		slog.String("wire_transport", d.WireTransport), slog.String("phase", d.Phase), slog.Int("attempt", d.Attempt),
		slog.Bool("connection_reused", d.ConnectionReused), slog.String("continuation_mode", d.ContinuationMode),
		slog.String("reason", d.Reason), slog.String("request_id", d.RequestID),
		slog.Int64("account_id", d.AccountID), slog.Int64("client_key_id", d.ClientKeyID),
		slog.String("instance_id", d.InstanceID), slog.String("session_source", d.SessionSource),
		slog.String("client_transport", d.ClientTransport), slog.String("session_scope_fp", d.SessionScopeFP),
		slog.String("identity_fp", d.IdentityFP), slog.String("pool_key_fp", d.PoolKeyFP),
		slog.String("pool_scope_source", d.PoolScopeSource), slog.String("connection_id", d.ConnectionID),
		slog.String("history_decision", d.HistoryDecision), slog.String("error_code", d.ErrorCode), slog.Int("close_code", d.CloseCode), slog.Int("http_status", d.HTTPStatus),
	}
}

func (d wsSessionDiagnostic) log(logger *slog.Logger, level slog.Level, message string) {
	if logger != nil {
		logger.LogAttrs(context.Background(), level, message, d.attrs()...)
	}
}

func (c *Client) observeWSSession(req *Request, phase, reason string, level slog.Level) {
	if req.wsDiagnostic == nil {
		return
	}
	d := *req.wsDiagnostic
	d.Phase, d.Reason = phase, reason
	c.emitWSSession(req, d, level)
}

func (c *Client) emitWSSession(req *Request, d wsSessionDiagnostic, level slog.Level) {
	message := "websocket session decision"
	switch d.Phase {
	case "fallback_full":
		message = "websocket continuation rejected; retrying complete input"
	case "reconnect":
		message = "cached websocket failed preflight; reconnecting before sending"
	case "fallback_sse":
		message = "websocket transport failed; falling back to SSE"
	}
	d.log(c.cfg.Logger, level, message)
	if req.Sink != nil {
		if raw, err := json.Marshal(d); err == nil {
			// This is gateway metadata, never an upstream event. In particular it
			// must not affect response rules, send/usage accounting, or TTFT.
			req.Sink.OnFrame("internal", "transport", "ws_session", raw, nil)
		}
	}
}

func (c *Client) observeWSFailure(req *Request, phase string, err error) {
	if req.wsDiagnostic == nil {
		return
	}
	d := wsDiagnosticFailure(*req.wsDiagnostic, phase, err)
	level := slog.LevelWarn
	if errors.Is(err, context.Canceled) {
		level = slog.LevelDebug
	}
	c.emitWSSession(req, d, level)
}

func wsDiagnosticFailure(d wsSessionDiagnostic, phase string, err error) wsSessionDiagnostic {
	if phase == "probe_failed" {
		d.HistoryDecision = d.Reason
	}
	d.Phase, d.Reason = phase, wsDiagnosticErrorReason(err)
	d.ErrorCode = wsDiagnosticErrorCode(err)
	var failure *FailureError
	if errors.As(err, &failure) {
		d.HTTPStatus = failure.Status
	}
	var closeError *websocket.CloseError
	if errors.As(err, &closeError) {
		d.CloseCode = closeError.Code
	}
	return d
}

func wsDiagnosticErrorCode(err error) string {
	var detail *FailureError
	if !errors.As(err, &detail) {
		return ""
	}
	return diagnosticEnum(detail.Code, "previous_response_not_found", "websocket_connection_limit_reached",
		"invalid_request_error", "invalid_parameter", "unknown_parameter", "unsupported_parameter")
}

func (c *Client) observeSSEFallback(req *Request, err error) {
	if req.wsDiagnostic == nil {
		req.wsDiagnostic = c.newWSSessionDiagnostic(req, "")
	}
	d := req.wsDiagnostic
	d.Attempt++
	d.WireTransport, d.ContinuationMode = "sse", "full"
	d.ConnectionID, d.ConnectionReused = "", false
	c.emitWSSession(req, wsDiagnosticFailure(*d, "fallback_sse", err), slog.LevelWarn)
}

// Classify errors without copying provider messages, URLs, headers, or payloads.
func wsDiagnosticErrorReason(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), IsIdleTimeoutError(err):
		return "timeout"
	case errors.Is(err, ErrPoolBusy):
		return "pool_busy"
	case errors.Is(err, ErrContinuationUnavailable):
		return "continuation_unavailable"
	case errors.Is(err, ErrWSFrameTooLarge), errors.Is(err, websocket.ErrReadLimit):
		return "frame_too_large"
	case errors.Is(err, ErrWSMaxAge):
		return "max_age"
	}
	var failure *FailureError
	if errors.As(err, &failure) {
		return "handshake_rejected"
	}
	var closeError *websocket.CloseError
	if errors.As(err, &closeError) {
		return "connection_closed"
	}
	var networkError net.Error
	if errors.As(err, &networkError) {
		if networkError.Timeout() {
			return "timeout"
		}
		return "connection_failed"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, websocket.ErrBadHandshake) {
		return "connection_failed"
	}
	return "setup_failed"
}

func (p *wsPool) setDiagnostic(key string, conn *wsConn, d *wsSessionDiagnostic) {
	if d == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if key == "" || p.entries[key] == conn {
		conn.diagnostic = *d
	}
}

// Called under pool.mu. Timer callbacks only log; they never retain or invoke a
// request Sink, whose observers are owned by the request's single goroutine.
func (p *wsPool) logDiscardLocked(key string, conn *wsConn, reason string) {
	d := conn.diagnostic
	d.Phase, d.Reason = "discarded", reason
	d.ConnectionID = conn.id
	d.PoolKeyFP = diagnosticFingerprint("ws-pool-key", key)
	d.log(p.logger, slog.LevelDebug, "websocket pool connection discarded")
}
