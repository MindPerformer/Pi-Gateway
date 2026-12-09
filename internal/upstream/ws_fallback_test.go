package upstream

import (
	"encoding/json"
	"testing"
)

func TestWSContinuationRejectionRequiresUnexecutedRequest(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"missing-parent", `{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"previous_response_not_found","param":"previous_response_id"}}`, true},
		{"missing-parent-404", `{"type":"error","status":404,"error":{"code":"previous_response_not_found"}}`, true},
		{"untyped-rejection", `{"error":{"code":"previous_response_not_found"}}`, true},
		{"connection-limit", `{"type":"error","status":400,"error":{"code":"websocket_connection_limit_reached"}}`, true},
		{"parent-parameter", `{"type":"error","error":{"type":"invalid_request_error","param":"previous_response_id","message":"Invalid parent"}}`, true},
		{"unsupported-parent", `{"type":"error","error":{"code":"unsupported_parameter","param":"previous_response_id"}}`, true},
		{"missing-parent-message", `{"type":"error","error":{"type":"invalid_request_error","message":"Previous response with id 'resp_old' not found."}}`, true},
		{"missing-parent-short-message", `{"type":"error","error":{"type":"invalid_request_error","message":"Previous response not found."}}`, true},
		{"missing-tool-context", `{"type":"error","error":{"type":"invalid_request_error","message":"No tool call found for function call output with call_id call_1.","param":"input"}}`, true},
		{"missing-tool-context-indexed", `{"type":"error","error":{"type":"invalid_request_error","message":"No tool call found for function call output with call_id call_1.","param":"input[0]"}}`, true},
		{"ordinary-input-error", `{"type":"error","error":{"type":"invalid_request_error","param":"input","message":"Invalid input"}}`, false},
		{"other-parameter", `{"type":"error","error":{"code":"unknown_parameter","param":"temperature"}}`, false},
		{"authentication", `{"type":"error","status":401,"error":{"code":"previous_response_not_found"}}`, false},
		{"permission", `{"type":"error","status":403,"error":{"code":"previous_response_not_found"}}`, false},
		{"rate-limit", `{"type":"error","status":429,"error":{"code":"rate_limit_exceeded","param":"previous_response_id"}}`, false},
		{"server-failure", `{"type":"error","status":503,"error":{"code":"previous_response_not_found"}}`, false},
		{"unrelated-error-message", `{"type":"error","error":{"type":"server_error","message":"Previous response not found."}}`, false},
		{"failed-response", `{"type":"response.failed","error":{"code":"previous_response_not_found"}}`, false},
		{"response-object", `{"type":"error","response":{},"error":{"code":"previous_response_not_found"}}`, false},
		{"response-id", `{"type":"error","response_id":"resp_running","error":{"code":"previous_response_not_found"}}`, false},
		{"reported-usage", `{"type":"error","usage":{"input_tokens":10,"output_tokens":1},"error":{"code":"previous_response_not_found"}}`, false},
		{"reported-zero-usage", `{"type":"error","usage":{"input_tokens":0,"output_tokens":0},"error":{"code":"previous_response_not_found"}}`, false},
		{"created-with-error", `{"type":"response.created","error":{"code":"previous_response_not_found"}}`, false},
		{"ordinary-event", `{"type":"response.in_progress"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var data map[string]any
			if err := json.Unmarshal([]byte(tc.raw), &data); err != nil {
				t.Fatal(err)
			}
			kind, _ := data["type"].(string)
			event := &Event{Type: kind, Raw: []byte(tc.raw), Data: data}
			if got := isWSContinuationRejection(event, FailureFromEvent(event)); got != tc.want {
				t.Fatalf("recoverable = %v, want %v: %s", got, tc.want, tc.raw)
			}
		})
	}
}
