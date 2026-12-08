package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"

	"pi-gateway/internal/capture"
	"pi-gateway/internal/store"
)

// A rejected upgrade is still an unsubmitted generation. The client socket
// must survive the HTTP fallback, and both attempts belong to one settlement.
func TestSIWCWebsocketHandshakeFallbackPreservesClientAndSettlement(t *testing.T) {
	for _, tc := range []struct {
		transport string
		status    int
	}{
		{transport: "websocket", status: http.StatusNotFound},
		{transport: "websocket-cached", status: http.StatusMethodNotAllowed},
		{transport: "auto", status: http.StatusUpgradeRequired},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.transport, tc.status), func(t *testing.T) {
			var handshakes, generations atomic.Int32
			h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if websocket.IsWebSocketUpgrade(r) {
					handshakes.Add(1)
					http.Error(w, "Responses WebSocket is unavailable", tc.status)
					return
				}
				if r.Method != http.MethodPost {
					t.Errorf("fallback method = %s, want POST", r.Method)
					http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
					return
				}
				generations.Add(1)
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode fallback request: %v", err)
					http.Error(w, "invalid JSON", http.StatusBadRequest)
					return
				}
				if body["type"] != nil || body["stream"] != true || body["model"] != "gpt-5.5" {
					t.Errorf("fallback did not retain the HTTP Responses request: %+v", body)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				for _, event := range unifiedRulesEvents {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
				}
			}), tc.transport)
			t.Cleanup(h.dataPlane.Close)

			account, err := h.store.GetAccount(t.Context(), h.accountID)
			if err != nil {
				t.Fatal(err)
			}
			account.AccountID = "chatgpt:ws-fallback@example.com"
			account.AccessToken = "siwc-fallback-test-token"
			if err := h.store.UpdateAccount(t.Context(), account); err != nil {
				t.Fatal(err)
			}

			events, record := unifiedWSResponse(t, h, `{"type":"response.create","model":"gpt-5.5","input":[{"role":"user","content":"hello"}]}`)
			// Wait for the hijacked handler's entire finish path, including the
			// budget write after the usage row, before reading settled totals.
			h.dataPlane.Close()
			if handshakes.Load() != 1 || generations.Load() != 1 {
				t.Fatalf("upstream handshakes/generations = %d/%d, want 1/1", handshakes.Load(), generations.Load())
			}
			if len(events) != len(unifiedRulesEvents) {
				t.Fatalf("client received %d WebSocket events, want %d: %s", len(events), len(unifiedRulesEvents), events)
			}
			for i, want := range []string{"response.created", "response.output_text.delta", "response.completed"} {
				if got := unifiedObject(t, events[i])["type"]; got != want {
					t.Errorf("client WebSocket event %d = %v, want %s", i, got, want)
				}
			}
			if record.ClientTransport != "ws" || record.UpstreamTransport != "sse" || record.Status != http.StatusOK || record.Outcome != store.OutcomeOK {
				t.Fatalf("fallback capture = %s -> %s, status=%d outcome=%s", record.ClientTransport, record.UpstreamTransport, record.Status, record.Outcome)
			}
			if len(captureFrames(record, "in", store.KindSSEEvent)) != len(events) || len(captureFrames(record, capture.DirClientOut, store.KindWSFrame)) != len(events) {
				t.Fatal("capture did not preserve the upstream SSE and downstream WebSocket event hops")
			}
			if len(captureFrames(record, "out", store.KindWSFrame)) != 0 {
				t.Fatal("rejected handshake recorded an upstream response.create")
			}
			diagnostics := captureFrames(record, "out", "transport")
			if len(diagnostics) != 1 || diagnostics[0].Type != "fallback_sse" || diagnostics[0].Bytes == 0 {
				t.Fatalf("fallback diagnostic missing or duplicated: %+v", diagnostics)
			}

			rows, total, err := h.store.ListUsageRecords(t.Context(), store.UsageFilter{Limit: 10})
			if err != nil || total != 1 || len(rows) != 1 {
				t.Fatalf("fallback created multiple usage attempts: total=%d rows=%d err=%v", total, len(rows), err)
			}
			usage := rows[0]
			if usage.ClientTransport != "ws" || usage.UpstreamTransport != "sse" || usage.Outcome != "succeeded" || usage.StatusCode != http.StatusOK {
				t.Errorf("fallback usage = %s -> %s, status=%d outcome=%s", usage.ClientTransport, usage.UpstreamTransport, usage.StatusCode, usage.Outcome)
			}
			if usage.InputTokens == nil || *usage.InputTokens != 11 || usage.OutputTokens == nil || *usage.OutputTokens != 7 || usage.TotalTokens == nil || *usage.TotalTokens != 18 {
				t.Fatalf("fallback lost or duplicated terminal usage: %+v", usage)
			}
			if usage.CostMicros == nil || *usage.CostMicros <= 0 {
				t.Fatalf("fallback did not price the completed generation: %+v", usage)
			}
			windows, err := h.store.KeyBudgetStatus(t.Context(), usage.APIKeyID, usage.CompletedAt)
			if err != nil || len(windows) != 2 {
				t.Fatalf("read settled budget: windows=%+v err=%v", windows, err)
			}
			for _, window := range windows {
				if window.UsedMicros != *usage.CostMicros {
					t.Errorf("%s budget = %d, want one generation charge %d", window.Period, window.UsedMicros, *usage.CostMicros)
				}
			}
		})
	}
}
