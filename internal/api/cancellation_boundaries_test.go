package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"pi-gateway/internal/accounts"
	"pi-gateway/internal/egress"
	"pi-gateway/internal/oauth"
	"pi-gateway/internal/store"
	"pi-gateway/internal/upstream"
)

type cancelRequestBuildTransport func(*http.Request) (*http.Response, error)

func (f cancelRequestBuildTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestRequestBuildCancellationDoesNotWriteOrDispatch(t *testing.T) {
	for _, clientTransport := range []string{"http", "websocket"} {
		t.Run(clientTransport, func(t *testing.T) {
			var generations, refreshes atomic.Int32
			h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				generations.Add(1)
				w.WriteHeader(http.StatusBadGateway)
			}), "sse")
			if _, err := h.store.ExecContext(t.Context(), `UPDATE accounts SET expires_at=1, oauth_client_id='issued-test-client' WHERE id=?`, h.accountID); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			factory := egress.NewFactory(egress.Options{})
			client, err := factory.HTTPClient("")
			if err != nil {
				t.Fatal(err)
			}
			// Cancellation occurs after prepare created the ledger row, inside
			// the token refresh used by newUpstreamRequest. No network is used.
			client.Transport = cancelRequestBuildTransport(func(r *http.Request) (*http.Response, error) {
				refreshes.Add(1)
				cancel()
				return nil, r.Context().Err()
			})
			h.dataPlane.accounts = accounts.New(h.store, oauth.NewClient(nil), factory, accounts.Options{Logger: discardLogger()})
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(cancellationDrainRequest)).WithContext(ctx)
			r.Header.Set("Authorization", "Bearer "+h.key)
			if clientTransport == "http" {
				writer := httptest.NewRecorder()
				writer.Code = 0
				h.dataPlane.handleResponsesHTTP(writer, r)
				if writer.Code != 0 || writer.Body.Len() != 0 {
					t.Fatalf("request-build cancellation wrote a response: status=%d bytes=%d", writer.Code, writer.Body.Len())
				}
			} else {
				// A cancelled exchange must not reach the socket; a nil connection
				// also catches any accidental write using a detached context.
				writer := newWSFrameWriter(nil)
				body := map[string]any{"model": "gpt-6.1-sol", "input": "test"}
				if err := h.dataPlane.serveWSExchange(ctx, writer, r, body, nil); !errors.Is(err, context.Canceled) {
					t.Fatalf("request-build cancellation lost its cause: %v", err)
				}
			}
			if refreshes.Load() != 1 || generations.Load() != 0 || !errors.Is(ctx.Err(), context.Canceled) {
				t.Fatalf("wrong cancellation boundary: refreshes=%d generations=%d context=%v", refreshes.Load(), generations.Load(), ctx.Err())
			}
			row := cancellationBoundaryRecord(t, h, 0)
			if row.UpstreamSendState != "not_sent" || row.TotalTokens != nil || row.CostMicros != nil {
				t.Fatalf("undispatched cancellation acquired usage: state=%s total=%v cost=%v", row.UpstreamSendState, row.TotalTokens, row.CostMicros)
			}
		})
	}
}

type failedAggregatedWriter struct {
	header       http.Header
	status       int
	headerWrites int
	writes       int
	shortWrite   bool
}

func (w *failedAggregatedWriter) Header() http.Header { return w.header }
func (w *failedAggregatedWriter) WriteHeader(status int) {
	w.status = status
	w.headerWrites++
}
func (w *failedAggregatedWriter) Write(raw []byte) (int, error) {
	w.writes++
	if w.shortWrite {
		return len(raw) - 1, nil
	}
	return 0, io.ErrClosedPipe
}

func TestAggregatedWriteFailurePreservesUsageAndSettlesOnce(t *testing.T) {
	for _, shortWrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("short=%t", shortWrite), func(t *testing.T) {
			var generations atomic.Int32
			h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				generations.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: %s\n\n", cancellationDrainTerminal)
			}), "sse")
			ctx := t.Context() // Still live when Write fails; only the I/O error identifies disconnection.
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(ctx)
			r.Header.Set("Authorization", "Bearer "+h.key)
			p, apiErr := h.dataPlane.prepare(ctx, r, []byte(`{"model":"gpt-6.1-sol","stream":false,"input":"test"}`), "sse")
			if apiErr != nil {
				t.Fatal(apiErr)
			}
			release := p.Release
			p.Release = nil
			defer release()
			req, err := h.dataPlane.newUpstreamRequest(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			writer := &failedAggregatedWriter{header: make(http.Header), shortWrite: shortWrite}
			outcome, err := h.dataPlane.serveAggregated(writer, ctx, p, req)
			var closed *upstream.DownstreamClosedError
			wantCause := io.ErrClosedPipe
			if shortWrite {
				wantCause = io.ErrShortWrite
			}
			if outcome != store.OutcomeAborted || !errors.As(err, &closed) || !errors.Is(err, wantCause) || ctx.Err() != nil {
				t.Fatalf("aggregate write failure = %q, %v, context=%v", outcome, err, ctx.Err())
			}
			h.dataPlane.finish(ctx, p, outcome, err)
			if generations.Load() != 1 || writer.status != http.StatusOK || writer.headerWrites != 1 || writer.writes != 1 {
				t.Fatalf("replayed generation or appended client error: generations=%d status=%d headers=%d writes=%d", generations.Load(), writer.status, writer.headerWrites, writer.writes)
			}
			row := cancellationBoundaryRecord(t, h, 1)
			if row.InputTokens == nil || *row.InputTokens != 1000 || row.OutputTokens == nil || *row.OutputTokens != 100 || row.TotalTokens == nil || *row.TotalTokens != 1100 || row.CostMicros == nil || *row.CostMicros <= 0 {
				t.Fatalf("aggregate delivery failure lost real usage: input=%v output=%v total=%v cost=%v", row.InputTokens, row.OutputTokens, row.TotalTokens, row.CostMicros)
			}
			windows, err := h.store.KeyBudgetStatus(ctx, row.APIKeyID, row.CompletedAt)
			if err != nil || len(windows) != 2 {
				t.Fatalf("settled budgets: %+v, %v", windows, err)
			}
			for _, window := range windows {
				if window.UsedMicros != *row.CostMicros {
					t.Fatalf("%s budget = %d, want one charge of %d", window.Period, window.UsedMicros, *row.CostMicros)
				}
			}
		})
	}
}

func cancellationBoundaryRecord(t *testing.T, h *testHarness, wantCharges int) store.UsageRecord {
	t.Helper()
	rows, total, err := h.store.ListUsageRecords(t.Context(), store.UsageFilter{Limit: 10})
	if err != nil || total != 1 || len(rows) != 1 {
		t.Fatalf("cancellation ledger: total=%d rows=%d error=%v", total, len(rows), err)
	}
	row := rows[0]
	if row.Outcome != "cancelled" || row.StatusCode != 499 {
		t.Fatalf("cancellation classified as %q with status %d", row.Outcome, row.StatusCode)
	}
	var charges int
	if err := h.store.QueryRowContext(t.Context(), `SELECT count(*) FROM key_charge_events WHERE request_id=?`, row.RequestID).Scan(&charges); err != nil || charges != wantCharges {
		t.Fatalf("charges=%d, want %d: %v", charges, wantCharges, err)
	}
	return row
}
