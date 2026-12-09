package upstream

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
)

func reconstructedContinuation(t *testing.T) ([]byte, *wsContinuation, map[string]any) {
	t.Helper()
	first := mustJSON(t, map[string]any{
		"model": "m", "input": []any{"first"}, "store": false,
		"client_metadata": map[string]any{"root_turn_id": "turn-1"},
		"stream_options":  map[string]any{"include_usage": true},
	})
	shape, input, ok := bodyExceptInput(first)
	if !ok {
		t.Fatal("invalid first turn")
	}
	output := []any{
		map[string]any{"type": "reasoning", "id": "rs_1", "status": "completed", "summary": []any{}, "encrypted_content": "opaque-reasoning"},
		map[string]any{"type": "message", "id": "msg_1", "status": "completed", "role": "assistant", "content": []any{
			map[string]any{"type": "output_text", "text": "answer", "annotations": []any{}, "logprobs": []any{}},
		}},
		map[string]any{"type": "function_call", "id": "fc_1", "status": "completed", "call_id": "call_1", "name": "lookup", "arguments": "{\"id\":1,\"annotations\":[]}"},
	}
	rebuilt := []any{
		"first",
		map[string]any{"type": "reasoning", "encrypted_content": "opaque-reasoning"},
		map[string]any{"type": "message", "role": "assistant", "content": []any{
			map[string]any{"type": "output_text", "text": "answer"},
		}},
		map[string]any{"type": "function_call", "call_id": "call_1", "name": "lookup", "arguments": "{\"id\":1,\"annotations\":[]}"},
		map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "result"},
	}
	second := map[string]any{
		"model": "m", "input": rebuilt, "store": false, "previous_response_id": nil,
		"client_metadata": map[string]any{"root_turn_id": "turn-2"},
		"stream_options":  map[string]any{"include_usage": false},
	}
	return first, &wsContinuation{bodyExceptInput: shape, lastInput: input, lastResponseItems: output, lastResponseID: "resp_1"}, second
}

func TestBuildDeltaBodyMatchesReconstructedResponseMetadata(t *testing.T) {
	_, baseline, second := reconstructedContinuation(t)
	inputBefore := mustJSON(t, second)
	outputBefore := mustJSON(t, baseline.lastResponseItems)
	delta, ok := buildDeltaBody(inputBefore, baseline)
	if !ok {
		t.Fatal("equivalent client history did not continue the prior response")
	}
	got := mustDecode(t, delta)
	wantInput := second["input"].([]any)[4:]
	if got["previous_response_id"] != "resp_1" || !jsonEqual(got["input"], wantInput) {
		t.Fatalf("wrong continuation: %s", delta)
	}
	if !jsonEqual(got["client_metadata"], second["client_metadata"]) || !jsonEqual(got["stream_options"], second["stream_options"]) {
		t.Fatal("comparison changed the current turn's actual options")
	}
	if !bytes.Equal(inputBefore, mustJSON(t, second)) || !bytes.Equal(outputBefore, mustJSON(t, baseline.lastResponseItems)) {
		t.Fatal("comparison mutated the request or cached response")
	}
	// Pooled baselines use encoded arrays; they must have identical semantics.
	baseline.size()
	if encodedDelta, ok := buildDeltaBody(inputBefore, baseline); !ok || !bytes.Equal(delta, encodedDelta) {
		t.Fatal("encoded pool baseline changed continuation matching")
	}
}

func TestBuildDeltaBodyPreservesContinuationSemantics(t *testing.T) {
	for _, change := range []string{"text", "call_id", "arguments", "name", "encrypted_content", "item_reference", "unknown_item", "opaque_arguments"} {
		t.Run(change, func(t *testing.T) {
			assertChangedContinuationHistory(t, change)
		})
	}
}

func assertChangedContinuationHistory(t *testing.T, change string) {
	t.Helper()
	_, baseline, second := reconstructedContinuation(t)
	changeContinuationHistory(change, baseline, second["input"].([]any))
	if _, ok := buildDeltaBody(mustJSON(t, second), baseline); ok {
		t.Fatalf("%s was incorrectly treated as equivalent context", change)
	}
}

func changeContinuationHistory(change string, baseline *wsContinuation, input []any) {
	switch change {
	case "text":
		input[2].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] = "edited answer"
	case "call_id", "arguments", "name":
		input[3].(map[string]any)[change] = "different"
	case "encrypted_content":
		input[1].(map[string]any)[change] = "different"
	case "item_reference", "unknown_item":
		baseline.lastResponseItems[0] = map[string]any{"type": change, "id": "original"}
		input[1] = map[string]any{"type": change, "id": "different"}
	case "opaque_arguments":
		baseline.lastResponseItems[2].(map[string]any)["arguments"] = map[string]any{"annotations": []any{"meaningful"}}
		input[3].(map[string]any)["arguments"] = map[string]any{}
	}
}

func TestContinuationUnknownOutputDoesNotInventEmptyBaseline(t *testing.T) {
	for _, outputMode := range []string{"missing", "null", "empty"} {
		t.Run(outputMode, func(t *testing.T) {
			assertContinuationOutputMode(t, outputMode)
		})
	}
}

type continuationOutputBackend struct {
	outputMode  string
	frames      chan map[string]any
	connections atomic.Int64
}

func (b *continuationOutputBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	b.connections.Add(1)
	defer conn.Close()
	for turn := 1; ; turn++ {
		var frame map[string]any
		if conn.ReadJSON(&frame) != nil {
			return
		}
		b.frames <- frame
		if conn.WriteJSON(b.terminalResponse(turn)) != nil {
			return
		}
	}
}

func (b *continuationOutputBackend) terminalResponse(turn int) map[string]any {
	response := map[string]any{"id": fmt.Sprintf("r%d", turn), "status": "completed"}
	switch b.outputMode {
	case "null":
		response["output"] = nil
	case "empty":
		response["output"] = []any{}
	}
	return map[string]any{"type": "response.completed", "response": response}
}

func assertContinuationOutputMode(t *testing.T, outputMode string) {
	t.Helper()
	backend := &continuationOutputBackend{outputMode: outputMode, frames: make(chan map[string]any, 3)}
	server := httptest.NewServer(backend)
	defer server.Close()
	client := testClient(t, server.URL)
	request := continuationRequest(1, "known-output")
	runContinuation(t, client, request)
	<-backend.frames
	fullInput := []any{"one", "assistant history", "next"}
	request.Body = mustJSON(t, map[string]any{"model": "m", "input": fullInput})
	runContinuation(t, client, request)
	assertContinuationOutputFrame(t, outputMode, <-backend.frames, fullInput)
	// Missing output prevents automatic trimming, but a client can still
	// explicitly continue the completed response on this same live socket.
	runContinuation(t, client, explicitRequest(t, request, "r2", []any{"explicit delta"}))
	explicit := <-backend.frames
	if backend.connections.Load() != 1 || explicit["previous_response_id"] != "r2" {
		t.Fatalf("explicit live continuation was lost: %v", explicit)
	}
}

func assertContinuationOutputFrame(t *testing.T, outputMode string, next map[string]any, fullInput []any) {
	t.Helper()
	if outputMode == "empty" {
		if next["previous_response_id"] != "r1" || !jsonEqual(next["input"], fullInput[1:]) {
			t.Fatalf("confirmed empty output did not permit delta: %v", next)
		}
		return
	}
	if next["previous_response_id"] != nil || !jsonEqual(next["input"], fullInput) {
		t.Fatalf("unknown output was treated as empty and duplicated history: %v", next)
	}
}
