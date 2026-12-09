package upstream

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

// wsContinuationRejection is internal proof that an automatically shortened
// request was rejected before a response began. Its full original body is still
// available to streamWS; explicit client deltas never produce this marker.
type wsContinuationRejection struct{ cause error }

func (e *wsContinuationRejection) Error() string { return e.cause.Error() }
func (e *wsContinuationRejection) Unwrap() error { return e.cause }

func (x *wsExchange) canRecoverContinuation(ctx context.Context, event *Event, failure error) bool {
	if !x.automaticDelta || x.explicit || x.emitted || cancelDrainSendError(ctx) != nil {
		return false
	}
	return isWSContinuationRejection(event, failure)
}

func isWSContinuationRejection(event *Event, failure error) bool {
	if event == nil || (event.Type != EventError && event.Type != "") || failure == nil {
		return false
	}
	// A response object, ID, or usage is evidence that execution may have begun.
	// In particular, response.failed is not a request-validation rejection.
	if event.Data["response"] != nil || ExtractResponseID(event.Data) != "" || ExtractUsage(event.Data).HasUsage {
		return false
	}
	var detail *FailureError
	if !errors.As(failure, &detail) || (detail.Status != 0 && detail.Status != 400 && detail.Status != 404) {
		return false
	}
	switch detail.Code {
	case "previous_response_not_found", "websocket_connection_limit_reached":
		return true
	case "invalid_request_error", "invalid_parameter", "unknown_parameter", "unsupported_parameter":
		return continuationValidationError(event.Data, detail.Message)
	default:
		return false
	}
}

func continuationValidationError(data map[string]any, message string) bool {
	fields, _ := data["error"].(map[string]any)
	param, _ := fields["param"].(string)
	if param == "previous_response_id" {
		return true
	}
	message = strings.ToLower(strings.TrimSpace(message))
	if message == "previous response not found" || message == "previous response not found." {
		return true
	}
	if strings.HasPrefix(message, "previous response with id ") && strings.HasSuffix(message, " not found.") {
		return true
	}
	// The full original request retains the tool call and its result together.
	// Other input validation failures will not be repaired by replaying history.
	return strings.HasPrefix(message, "no tool call found for function call output with call_id ") &&
		(param == "" || param == "input" || strings.HasPrefix(param, "input["))
}

func (x *wsExchange) rejectContinuation(ctx context.Context, event *Event, failure error) error {
	finishRejectedDrainAttempt(ctx)
	if x.request.Sink != nil {
		// Keep the actual rejection as a diagnostic, outside the successful
		// response stream used for rules replay and usage/model extraction.
		x.request.Sink.OnFrame("in", "ws_error", event.Type, event.Raw, nil)
	}
	x.client.pool.setBaseline(x.key, x.connection, nil, 0, nil)
	x.connection.lastResponseID = ""
	x.connection.markDead()
	x.keep = false
	return &wsContinuationRejection{cause: failure}
}

func (x *wsExchange) observeFullFallback(rejected *wsContinuationRejection) {
	if d := x.request.wsDiagnostic; d != nil {
		observation := *d
		observation.Phase, observation.Reason = "fallback_full", "continuation_rejected"
		observation.ErrorCode = wsDiagnosticErrorCode(rejected)
		x.client.emitWSSession(x.request, observation, slog.LevelWarn)
	}
	if x.request.Sink != nil {
		x.request.Sink.OnFrame("out", "transport", "fallback_full", []byte(rejected.Error()), nil)
	}
	if d := x.request.wsDiagnostic; d != nil {
		d.Attempt++
		d.ConnectionID, d.ConnectionReused = "", false
		d.ContinuationMode, d.Reason = "full", "continuation_rejected"
	}
}

// reconnect replaces the rejected socket without yielding this request's lane
// to queued turns. The old watcher has already joined before this is called.
func (x *wsExchange) reconnect(ctx context.Context) error {
	if err := cancelDrainSendError(ctx); err != nil {
		return err
	}
	if err := x.client.pool.reserveReplacement(x.key, x.connection); err != nil {
		return err
	}
	x.result = &StreamResult{Transport: "websocket"}
	if x.request.Sink != nil {
		x.request.Sink.OnRequestHeaders(x.client.cfg.WSURL, x.request.WSHeaders)
	}
	socket, response, err := x.client.dialWS(ctx, x.request)
	if response != nil {
		x.result.Status = response.StatusCode
	}
	if err != nil {
		// The previous delta was affirmatively rejected; this replacement has
		// sent no create. Existing HTTP fallback can still send the full body.
		return &transportError{err: err, transport: "websocket", requestNotSent: true}
	}
	conn := newWSConnection(x.request, socket)
	if !x.client.pool.register(x.key, conn) {
		closeWSHandshake(socket, response)
		return fmt.Errorf("upstream: pool closed")
	}
	x.connection, x.keep = conn, true
	return nil
}

// reserveReplacement retires the broken socket and reserves its capacity while
// keeping the caller's existing lease. A waiter cannot overtake the full retry.
func (p *wsPool) reserveReplacement(key string, conn *wsConn) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removeReasonLocked(key, conn, "continuation_rejected")
	if p.closed {
		return fmt.Errorf("upstream: pool closed")
	}
	slot := p.slots[key]
	if slot == nil || !slot.busy || slot.reserved {
		return fmt.Errorf("upstream: websocket replacement requires its active pool lease")
	}
	p.evictIdleForReservationLocked()
	if len(p.entries)+p.reservations >= p.maxConnections {
		return ErrPoolBusy
	}
	slot.reserved = true
	p.reservations++
	return nil
}
