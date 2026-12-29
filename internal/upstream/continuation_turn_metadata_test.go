package upstream

import (
	"encoding/json"
	"testing"
)

// Only the latest server-generated response items may lose known bookkeeping.
// The preceding request remains an exact digest even for these same fields.
func TestContinuationTurnMetadataOmissions(t *testing.T) {
	for _, typ := range []string{"reasoning", "message", "function_call", "custom_tool_call"} {
		for _, scenario := range []string{"exact", "metadata", "both", "passthrough", "changed_metadata", "changed_passthrough", "unknown_metadata", "unknown_passthrough", "unrelated_turn", "added_metadata", "null_metadata", "null_passthrough", "old_null", "new_null", "opaque_changed", "old_input_changed", "short_history"} {
			t.Run(typ+"/"+scenario, func(t *testing.T) {
				_, baseline, second := reconstructedContinuation(t)
				old := map[string]any{"type": typ, "metadata": map[string]any{"turn_id": "turn-1"}, "internal_chat_message_metadata_passthrough": map[string]any{"turn_id": "turn-1", "create_time": json.Number("1798441393.125")}, "id": "item-1", "status": "completed"}
				switch typ {
				case "reasoning":
					old["encrypted_content"] = "opaque"
				case "message":
					old["role"], old["content"] = "assistant", []any{map[string]any{"type": "output_text", "text": "original"}}
				case "function_call":
					old["call_id"], old["name"], old["arguments"] = "call-1", "lookup", "{ \"n\": 1 }"
				case "custom_tool_call":
					old["call_id"], old["name"], old["input"] = "call-1", "lookup", "opaque"
				}
				if scenario == "unknown_metadata" {
					old["metadata"].(map[string]any)["application"] = "important"
				}
				if scenario == "unknown_passthrough" {
					old["internal_chat_message_metadata_passthrough"].(map[string]any)["application"] = "important"
				}
				if scenario == "unrelated_turn" {
					old["metadata"].(map[string]any)["turn_id"] = "unrelated"
				}
				if scenario == "added_metadata" || scenario == "new_null" {
					delete(old, "metadata")
				}
				if scenario == "old_null" {
					old["metadata"] = nil
				}
				current := mustDecode(t, mustJSON(t, old))
				switch scenario {
				case "metadata", "unknown_metadata", "unrelated_turn", "old_null":
					delete(current, "metadata")
				case "both", "unknown_passthrough":
					delete(current, "metadata")
					delete(current, "internal_chat_message_metadata_passthrough")
				case "passthrough":
					delete(current, "internal_chat_message_metadata_passthrough")
				case "changed_metadata":
					current["metadata"].(map[string]any)["turn_id"] = "other"
				case "changed_passthrough":
					current["internal_chat_message_metadata_passthrough"].(map[string]any)["create_time"] = 123
				case "added_metadata":
					current["metadata"] = map[string]any{"turn_id": "turn-1"}
				case "null_metadata", "new_null":
					current["metadata"] = nil
				case "null_passthrough":
					current["internal_chat_message_metadata_passthrough"] = nil
				case "opaque_changed":
					delete(current, "metadata")
					switch typ {
					case "reasoning":
						current["encrypted_content"] = "changed"
					case "message":
						current["content"] = []any{map[string]any{"type": "output_text", "text": "changed"}}
					case "function_call":
						current["arguments"] = "{\"n\":1}" // same parsed JSON, different opaque bytes
					case "custom_tool_call":
						current["input"] = "changed"
					}
				}
				baseline.lastResponseItems = []any{old}
				second["input"] = []any{"first", current, "next"}
				if scenario == "old_input_changed" {
					second["input"].([]any)[0] = "edited"
				}
				if scenario == "short_history" {
					second["input"] = []any{"first"}
				}
				want := "generated_output_mismatch"
				switch scenario {
				case "exact", "metadata", "both", "passthrough", "old_null", "new_null":
					want = "matched"
				case "old_input_changed":
					want = "input_prefix_mismatch"
				case "short_history":
					want = "history_length_mismatch"
				}
				for _, encoded := range []bool{false, true} {
					if encoded {
						baseline.size()
					}
					delta, got := buildDeltaBodyWithReason(mustJSON(t, second), baseline)
					if got != want {
						t.Fatalf("encoded=%t: reason=%s, want %s", encoded, got, want)
					}
					if got == "matched" {
						body := mustDecode(t, delta)
						if body["previous_response_id"] != "resp_1" || !jsonEqual(body["input"], []any{"next"}) {
							t.Fatal("continuation did not preserve only the new input")
						}
					}
				}
			})
		}
	}
}
