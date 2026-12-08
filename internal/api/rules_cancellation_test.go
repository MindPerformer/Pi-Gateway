package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"pi-gateway/internal/piwire"
	"pi-gateway/internal/rules"
	"pi-gateway/internal/store"
	"pi-gateway/internal/upstream"
)

func TestResponseRulesPreserveCancellationCause(t *testing.T) {
	engine, err := rules.Compile(nil)
	if err != nil {
		t.Fatal(err)
	}
	contexts := map[string]func() (context.Context, context.CancelFunc){
		"canceled": func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		},
		"deadline": func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		},
	}
	for name, newContext := range contexts {
		for _, phase := range []string{"event", "body"} {
			t.Run(name+"/"+phase, func(t *testing.T) {
				ctx, cancel := newContext()
				defer cancel()
				p := &prepared{RuleEngine: engine, Built: &piwire.BuiltRequest{Model: "gpt-6.2-sol"}}
				var err error
				if phase == "event" {
					_, err = p.applyResponseEventRules(ctx, &upstream.Event{
						Type: "response.output_text.delta",
						Data: map[string]any{"type": "response.output_text.delta", "delta": "hello"},
					})
				} else {
					_, err = p.applyResponseBodyRules(ctx, map[string]any{"id": "resp-canceled"})
				}
				if !errors.Is(err, ctx.Err()) {
					t.Fatalf("response rule lost cancellation cause: got %v, want %v", err, ctx.Err())
				}
			})
		}
	}
}

type cancelOnResponseHeaders struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w *cancelOnResponseHeaders) Header() http.Header {
	w.cancel()
	return w.ResponseRecorder.Header()
}

func TestAggregatedCancellationAfterTerminalDoesNotWrite(t *testing.T) {
	for _, withRules := range []bool{false, true} {
		t.Run(fmt.Sprintf("rules=%t", withRules), func(t *testing.T) {
			h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("X-Request-ID", "req-terminal")
				_, _ = fmt.Fprintf(w, "data: %s\n\n", cancellationDrainTerminal)
			}), "sse")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(ctx)
			r.Header.Set("Authorization", "Bearer "+h.key)
			p, apiErr := h.dataPlane.prepare(ctx, r, []byte(`{"model":"gpt-6.1-sol","stream":false,"input":"test"}`), "sse")
			if apiErr != nil {
				t.Fatal(apiErr)
			}
			defer p.Release()
			req, err := h.dataPlane.newUpstreamRequest(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			if !withRules {
				p.RuleEngine = nil
			}
			// Cancel when safe upstream headers are copied, after the terminal
			// has arrived but before response body rules and client delivery.
			recorder := httptest.NewRecorder()
			recorder.Code = 0
			writer := &cancelOnResponseHeaders{ResponseRecorder: recorder, cancel: cancel}
			outcome, err := h.dataPlane.serveAggregated(writer, ctx, p, req)
			if outcome != store.OutcomeAborted || !errors.Is(err, context.Canceled) {
				t.Fatalf("terminal cancellation = %q, %v", outcome, err)
			}
			if recorder.Code != 0 || recorder.Body.Len() != 0 {
				t.Fatalf("wrote to canceled client: status=%d, bytes=%d", recorder.Code, recorder.Body.Len())
			}
		})
	}
}
