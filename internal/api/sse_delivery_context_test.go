package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"testing"
	"time"

	"pi-gateway/internal/piwire"
	"pi-gateway/internal/rules"
	"pi-gateway/internal/upstream"
)

func TestSSEDeliveryContextObservesCancellationBeforeDispatch(t *testing.T) {
	for _, cancelBeforeConstruction := range []bool{false, true} {
		t.Run(fmt.Sprintf("before_construction=%t", cancelBeforeConstruction), func(t *testing.T) {
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			if cancelBeforeConstruction {
				cancel()
			}
			completion := newSSEDeliveryContext(parent, nil)
			defer completion.close()
			cancel()
			// No waiting for AfterFunc: dispatch checks must observe cancellation now.
			assertSSEBoundaryError(t, completion.Err(), context.Canceled)
			assertSSEBoundaryError(t, completion.beginTerminal(), context.Canceled)
			assertSSENotAcknowledged(t, completion)
		})
	}
}

func TestSSEDeliveryContextHardLimitsSurviveTerminalProtection(t *testing.T) {
	for _, acknowledged := range []bool{false, true} {
		t.Run(fmt.Sprintf("deadline/acknowledged=%t", acknowledged), func(t *testing.T) {
			t.Parallel()
			parent, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			completion := newSSEDeliveryContext(parent, nil)
			defer completion.close()
			beginSSEBoundary(t, completion, acknowledged)
			cancel()
			assertSSEBoundaryLive(t, completion)
			awaitSSEBoundaryCancellation(t, completion, context.DeadlineExceeded, context.DeadlineExceeded)
		})
		t.Run(fmt.Sprintf("shutdown/acknowledged=%t", acknowledged), func(t *testing.T) {
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			shutdown, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			completion := newSSEDeliveryContext(parent, shutdown)
			defer completion.close()
			beginSSEBoundary(t, completion, acknowledged)
			cancel()
			assertSSEBoundaryLive(t, completion)
			cause := errors.New("gateway shutdown")
			stop(cause)
			awaitSSEBoundaryCancellation(t, completion, context.Canceled, cause)
		})
	}
}

func TestSSEDeliveryContextCustomCancellationIsNeverShielded(t *testing.T) {
	for _, cause := range []error{errors.New("service canceled request"), fmt.Errorf("forced cancellation: %w", context.Canceled)} {
		for _, acknowledged := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/acknowledged=%t", cause, acknowledged), func(t *testing.T) {
				parent, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				completion := newSSEDeliveryContext(parent, nil)
				defer completion.close()
				beginSSEBoundary(t, completion, acknowledged)
				cancel(cause)
				assertSSEBoundaryError(t, completion.Err(), context.Canceled)
				assertSSEBoundaryError(t, context.Cause(completion), cause)
			})
		}
	}
}

func beginSSEBoundary(t *testing.T, completion *sseDeliveryContext, acknowledged bool) {
	t.Helper()
	if err := completion.beginTerminal(); err != nil {
		t.Fatal(err)
	}
	if acknowledged {
		completion.finishTerminal(true)
	}
}

func assertSSEBoundaryLive(t *testing.T, completion *sseDeliveryContext) {
	t.Helper()
	if err := completion.Err(); err != nil {
		t.Fatalf("ordinary HTTP cancellation escaped terminal protection: %v", err)
	}
	select {
	case <-completion.Done():
		t.Fatal("protected context Done closed")
	default:
	}
}

func awaitSSEBoundaryCancellation(t *testing.T, completion *sseDeliveryContext, wantErr, wantCause error) {
	t.Helper()
	select {
	case <-completion.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("hard cancellation was shielded")
	}
	assertSSEBoundaryError(t, completion.Err(), wantErr)
	assertSSEBoundaryError(t, context.Cause(completion), wantCause)
}

func assertSSEBoundaryError(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}

func assertSSENotAcknowledged(t *testing.T, completion *sseDeliveryContext) {
	t.Helper()
	completion.mu.Lock()
	pending, delivered := completion.terminalWrite, completion.delivered
	completion.mu.Unlock()
	if pending || delivered {
		t.Fatalf("undelivered event enabled terminal protection: pending=%t delivered=%t", pending, delivered)
	}
}

type sseBoundaryWriter struct {
	*httptest.ResponseRecorder
	onWrite    func()
	onFlush    func()
	writeErr   error
	flushErr   error
	shortWrite bool
	flushes    int
}

func (w *sseBoundaryWriter) Write(raw []byte) (int, error) {
	if w.onWrite != nil {
		w.onWrite()
	}
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	if w.shortWrite {
		return len(raw) - 1, nil
	}
	return w.ResponseRecorder.Write(raw)
}

func (w *sseBoundaryWriter) FlushError() error {
	w.flushes++
	if w.onFlush != nil {
		w.onFlush()
	}
	w.ResponseRecorder.Flush()
	return w.flushErr
}

type sseBoundaryWriteCase struct {
	name        string
	writeErr    error
	flushErr    error
	shortWrite  bool
	wantErr     error
	wantFlushes int
}

func TestSSEDeliveryAcknowledgesOnlyCompleteWritesAndFlushes(t *testing.T) {
	for _, tc := range []sseBoundaryWriteCase{
		{name: "successful_flush", wantFlushes: 1},
		{name: "write_failure", writeErr: io.ErrClosedPipe, wantErr: io.ErrClosedPipe},
		{name: "short_write", shortWrite: true, wantErr: io.ErrShortWrite},
		{name: "flush_failure", flushErr: io.ErrClosedPipe, wantErr: io.ErrClosedPipe, wantFlushes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) { testSSEBoundaryWrite(t, tc) })
	}
}

func testSSEBoundaryWrite(t *testing.T, tc sseBoundaryWriteCase) {
	t.Helper()
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	completion := newSSEDeliveryContext(parent, nil)
	defer completion.close()
	writer := &sseBoundaryWriter{ResponseRecorder: httptest.NewRecorder(), writeErr: tc.writeErr, flushErr: tc.flushErr, shortWrite: tc.shortWrite, onFlush: cancel}
	if tc.writeErr != nil || tc.shortWrite {
		writer.onWrite = cancel
	}
	delivery := &sseDelivery{writer: writer, flusher: writer, prepared: &prepared{}, completion: completion}
	err := delivery.writeEvent(sseBoundaryEvent(t, upstream.EventResponseCompleted, "completed"), true)
	assertSSEBoundaryError(t, err, tc.wantErr)
	if writer.flushes != tc.wantFlushes {
		t.Fatalf("flushes = %d, want %d", writer.flushes, tc.wantFlushes)
	}
	if tc.wantErr != nil {
		assertSSENotAcknowledged(t, completion)
		assertSSEBoundaryError(t, completion.Err(), context.Canceled)
		var closed *upstream.DownstreamClosedError
		if !errors.As(err, &closed) {
			t.Fatalf("write failure lost downstream-closed classification: %v", err)
		}
		return
	}
	assertSSEBoundaryLive(t, completion)
	if !completion.delivered || completion.terminalWrite || writer.Body.Len() == 0 {
		t.Fatal("successful terminal flush was not acknowledged")
	}
}

func sseBoundaryEvent(t *testing.T, kind, status string) *upstream.Event {
	t.Helper()
	data := map[string]any{"type": kind, "response": map[string]any{"id": "guard-response", "status": status, "output": []any{}}}
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return &upstream.Event{Type: kind, Data: data, Raw: raw}
}

func TestSSEDeliveryDoesNotProtectUnsuccessfulOrSyntheticTerminals(t *testing.T) {
	for _, tc := range []struct{ name, kind, status string }{
		{"ordinary_event_with_completed_response", "response.output_text.delta", "completed"},
		{"failed_done", upstream.EventResponseDone, "failed"},
		{"incomplete_done", upstream.EventResponseDone, "incomplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			completion := newSSEDeliveryContext(parent, nil)
			defer completion.close()
			writer := &sseBoundaryWriter{ResponseRecorder: httptest.NewRecorder(), onFlush: cancel}
			delivery := &sseDelivery{writer: writer, flusher: writer, prepared: &prepared{}, completion: completion}
			if err := delivery.onEvent(completion, sseBoundaryEvent(t, tc.kind, tc.status)); err != nil {
				t.Fatal(err)
			}
			assertSSENotAcknowledged(t, completion)
			assertSSEBoundaryError(t, completion.Err(), context.Canceled)
		})
	}
}

func TestSSEDeliveryRulesCannotInventOrHideAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		name, original, replacement string
		drop, wantError             bool
	}{
		{"ordinary_promoted_to_terminal", "response.output_text.delta", upstream.EventResponseCompleted, false, true},
		{"terminal_replaced_with_delta", upstream.EventResponseCompleted, "response.output_text.delta", false, true},
		{"terminal_drop_rejected", upstream.EventResponseCompleted, "", true, true},
		{"ordinary_drop_allowed", "response.output_text.delta", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action := unifiedSet("replace", "", map[string]any{"$ref": map[string]any{"source": "client", "path": "/replacement"}})
			if tc.drop {
				action = unifiedAction("drop", "drop_event", nil)
			}
			engine, err := rules.Compile([]rules.Rule{unifiedEventRule("guard-boundary", tc.original, action)})
			if err != nil {
				t.Fatal(err)
			}
			p := &prepared{RuleEngine: engine, Built: &piwire.BuiltRequest{Model: "test-model"}, ClientBody: map[string]any{"replacement": sseBoundaryEvent(t, tc.replacement, "completed").Data}}
			event := sseBoundaryEvent(t, tc.original, "completed")
			if tc.original == "response.output_text.delta" {
				event = &upstream.Event{Type: tc.original,
					Data: map[string]any{"type": tc.original, "delta": "token"},
					Raw:  []byte(`{"type":"response.output_text.delta","delta":"token"}`)}
			}
			testSSERuleBoundary(t, p, event, tc.wantError)
		})
	}
}

func testSSERuleBoundary(t *testing.T, p *prepared, event *upstream.Event, wantError bool) {
	t.Helper()
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	completion := newSSEDeliveryContext(parent, nil)
	defer completion.close()
	writer := &sseBoundaryWriter{ResponseRecorder: httptest.NewRecorder()}
	delivery := &sseDelivery{writer: writer, flusher: writer, prepared: p, completion: completion}
	err := delivery.onEvent(completion, event)
	if (err != nil) != wantError {
		t.Fatalf("rule result = %v, want error=%t", err, wantError)
	}
	if writer.Body.Len() != 0 || writer.flushes != 0 {
		t.Fatal("rejected or dropped rule event reached downstream")
	}
	assertSSENotAcknowledged(t, completion)
	cancel()
	assertSSEBoundaryError(t, completion.Err(), context.Canceled)
}
