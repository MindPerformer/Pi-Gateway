package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Replay the actual downstream SSE terminal instead of copying the mock
// upstream's raw output. The two replay modes reflect observed client shapes.
func TestSSEWebSocketContinuationTurnMetadata(t *testing.T) {
	for _, omitPassthrough := range []bool{false, true} {
		t.Run(fmt.Sprintf("omit_passthrough=%t", omitPassthrough), func(t *testing.T) {
			b := newGatewayContinuationBackend()
			callType, outputType, payloadKey := "custom_tool_call", "custom_tool_call_output", "input"
			if omitPassthrough {
				callType, outputType, payloadKey = "function_call", "function_call_output", "arguments"
			}
			b.hook = func(conn *websocket.Conn, turn gatewayTurn) bool {
				meta := map[string]any{"turn_id": turn.id}
				passthrough := map[string]any{"turn_id": turn.id, "create_time": 1798441393.125}
				b.output = []any{
					map[string]any{"type": "reasoning", "id": "rs_" + turn.id, "status": "completed", "encrypted_content": "synthetic-" + turn.id, "metadata": meta, "internal_chat_message_metadata_passthrough": passthrough},
					map[string]any{"type": callType, "id": "tool_" + turn.id, "status": "completed", "call_id": "call_" + turn.id, "name": "lookup", payloadKey: "{ \"n\": 1 }", "metadata": meta, "internal_chat_message_metadata_passthrough": passthrough},
				}
				return true
			}
			h := newGatewayContinuationHarness(t, b, nil)
			// Enough inline image data to exercise the compact retained baseline.
			var content []any
			for i := 0; i < 15; i++ {
				content = append(content, map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + strings.Repeat("QUJD", 48*1024)})
			}
			history := []any{map[string]any{"type": "message", "role": "user", "content": content}}
			var parent string
			var connection int64
			var expected []any
			for turn := 1; turn <= 3; turn++ {
				body := sseReuseRequest(history)
				// Race-instrumented JSON encoding of the multi-MiB history can
				// exceed the default five-second test-only HTTP deadline.
				status, payload := gatewayHTTPWithTimeout(t, h, body, 30*time.Second)
				if status != http.StatusOK {
					t.Fatalf("turn %d: status=%d", turn, status)
				}
				wire := gatewayObservedTurn(t, b)
				if turn == 1 {
					connection = wire.connection
					if wire.body["previous_response_id"] != nil || len(wire.body["input"].([]any)) != 1 {
						t.Fatal("first turn not full")
					}
				} else if wire.connection != connection || wire.body["previous_response_id"] != parent || !reflect.DeepEqual(wire.body["input"], expected) {
					// Don't dump the images on a failure.
					t.Fatalf("turn %d: got parent=%v, want=%s; items=%d, want=%d", turn, wire.body["previous_response_id"], parent, len(wire.body["input"].([]any)), len(expected))
				}
				var terminal map[string]any
				for _, raw := range unifiedSSEEvents(t, payload) {
					var event map[string]any
					if err := json.Unmarshal(raw, &event); err != nil {
						t.Fatal(err)
					}
					if event["type"] == "response.completed" {
						terminal = event
					}
				}
				parent = gatewayResponseID(t, terminal)
				if parent != wire.id {
					t.Fatal("SSE terminal response ID differs from upstream")
				}
				for _, item := range terminal["response"].(map[string]any)["output"].([]any) {
					object := item.(map[string]any)
					if object["metadata"] == nil || object["internal_chat_message_metadata_passthrough"] == nil {
						t.Fatal("fixture lost upstream metadata before reaching the client")
					}
					delete(object, "metadata")
					if omitPassthrough {
						delete(object, "internal_chat_message_metadata_passthrough")
					}
					history = append(history, object)
				}
				expected = []any{map[string]any{"type": outputType, "call_id": "call_" + parent, "output": "found"}}
				history = append(history, expected...)
			}
			if b.connections.Load() != 1 || b.httpCalls.Load() != 0 {
				t.Fatal("SSE continuation did not remain on one upstream WebSocket")
			}
		})
	}
}
