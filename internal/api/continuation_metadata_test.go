package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"
)

func TestGatewayContinuationReconstructedHistoryWithoutClientParent(t *testing.T) {
	for _, transport := range []string{"http", "websocket"} {
		t.Run(transport, func(t *testing.T) {
			testGatewayReconstructedContinuation(t, transport)
		})
	}
}

func testGatewayReconstructedContinuation(t *testing.T, transport string) {
	t.Helper()
	b := newGatewayContinuationBackend()
	b.output = reconstructedGatewayOutput()
	h := newGatewayContinuationHarness(t, b, nil)
	exchange := reconstructedGatewayExchange(t, h, transport)

	first := gatewayCreate([]any{gatewayUser("first")}, "", "")
	first["client_metadata"] = map[string]any{"root_turn_id": "turn-1"}
	first["stream_options"] = map[string]any{"include_usage": true}
	firstID := exchange(first)
	firstTurn := gatewayObservedTurn(t, b)

	// A real client may keep semantic output while dropping response-only
	// fields. It still supplies full history and no parent response ID.
	result := map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "found"}
	nextUser := gatewayUser("continue")
	second := gatewayCreate([]any{
		gatewayUser("first"),
		map[string]any{"type": "reasoning", "encrypted_content": "reasoning-token"},
		map[string]any{"type": "message", "role": "assistant", "content": []any{
			map[string]any{"type": "output_text", "text": "Looking it up."},
		}},
		map[string]any{"type": "function_call", "call_id": "call_1", "name": "lookup", "arguments": "{}"},
		result, nextUser,
	}, "", "")
	second["previous_response_id"] = nil
	second["client_metadata"] = map[string]any{"root_turn_id": "turn-2"}
	second["stream_options"] = map[string]any{"include_usage": false}
	exchange(second)
	secondTurn := gatewayObservedTurn(t, b)

	if b.connections.Load() != 1 || firstTurn.connection != secondTurn.connection {
		t.Fatal("a stable conversation did not reuse its original socket")
	}
	if secondTurn.body["previous_response_id"] != firstID {
		t.Fatalf("gateway did not inject the real prior response ID: %v", secondTurn.body)
	}
	if !reflect.DeepEqual(secondTurn.body["input"], []any{result, nextUser}) {
		t.Fatalf("history was duplicated or new input changed: %v", secondTurn.body["input"])
	}
	if !reflect.DeepEqual(secondTurn.body["client_metadata"], second["client_metadata"]) {
		t.Fatal("comparison removed metadata from the actual request")
	}
	if transport == "http" && firstTurn.headers.Get("session-id") != "stable-conversation" {
		t.Fatal("request trace ID replaced the explicit session")
	}
}

func reconstructedGatewayOutput() []any {
	return []any{
		map[string]any{"type": "reasoning", "id": "rs_1", "status": "completed", "summary": []any{}, "encrypted_content": "reasoning-token"},
		map[string]any{"type": "message", "id": "msg_1", "status": "completed", "role": "assistant", "content": []any{
			map[string]any{"type": "output_text", "text": "Looking it up.", "annotations": []any{}, "logprobs": []any{}},
		}},
		map[string]any{"type": "function_call", "id": "fc_1", "status": "completed", "call_id": "call_1", "name": "lookup", "arguments": "{}"},
	}
}

func reconstructedGatewayExchange(t *testing.T, h *testHarness, transport string) func(map[string]any) string {
	t.Helper()
	if transport == "websocket" {
		conn := dialGatewayContinuation(t, h, h.key)
		return func(body map[string]any) string {
			return gatewayResponseID(t, gatewayExchange(t, conn, body))
		}
	}
	requestNumber := 0
	return func(body map[string]any) string {
		requestNumber++
		return reconstructedGatewayHTTP(t, h, body, requestNumber)
	}
}

func reconstructedGatewayHTTP(t *testing.T, h *testHarness, body map[string]any, requestNumber int) string {
	t.Helper()
	headers := http.Header{}
	headers.Set("session_id", "stable-conversation")
	headers.Set("x-client-request-id", fmt.Sprintf("request-%d", requestNumber))
	status, payload := gatewayHTTP(t, h, body, headers)
	if status != http.StatusOK {
		t.Fatalf("HTTP response: status=%d body=%s", status, payload)
	}
	return reconstructedGatewaySSEID(t, payload)
}

func reconstructedGatewaySSEID(t *testing.T, payload []byte) string {
	t.Helper()
	for _, raw := range unifiedSSEEvents(t, payload) {
		var event map[string]any
		if json.Unmarshal(raw, &event) == nil && event["type"] == "response.completed" {
			return gatewayResponseID(t, event)
		}
	}
	t.Fatalf("missing completed response: %s", payload)
	return ""
}
