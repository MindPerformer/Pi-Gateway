package upstream

import (
	"bytes"
	"encoding/json"

	"pi-gateway/internal/codexbridge"
	"pi-gateway/internal/piwire"
)

// wsContinuation mirrors Pi's CachedWebSocketContinuationState: it lets a reused
// session connection send only the new input items, as
// `{...body, previous_response_id: <last>, input: <delta>}`.
type wsContinuation struct {
	// bodyExceptInput is the previous turn's inference options, used to prove
	// the new turn is a continuation of the cached one.
	bodyExceptInput []byte
	lastInput       []any
	// lastResponseItems are the assistant items the previous response produced.
	lastResponseItems []any
	lastResponseID    string
	codexBridge       codexbridge.Profile
	// Pooled baselines retain serialized arrays, not decoded object graphs.
	// This makes the retained byte budget independent of JSON map overhead.
	encodedInput         []byte
	encodedResponseItems []byte
}

// size counts the complete retained JSON baseline; a caller must discard the
// entire baseline on overflow rather than retain a prefix that might miscompare.
func (c *wsContinuation) size() int64 {
	if c.encodedInput != nil {
		return int64(len(c.bodyExceptInput) + len(c.encodedInput) + len(c.encodedResponseItems) + len(c.lastResponseID))
	}
	input, err := json.Marshal(c.lastInput)
	if err != nil {
		return 1 << 62
	}
	output, err := json.Marshal(c.lastResponseItems)
	if err != nil {
		return 1 << 62
	}
	c.encodedInput, c.encodedResponseItems = input, output
	c.lastInput, c.lastResponseItems = nil, nil
	return int64(len(c.bodyExceptInput) + len(input) + len(output) + len(c.lastResponseID))
}

// bodyExceptInput compares inference options in a stable order. Per-turn client
// metadata and HTTP-only stream options do not change the conversation. They
// stay in the actual request; only this comparison view omits them.
func bodyExceptInput(body []byte) ([]byte, []any, bool) {
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, nil, false
	}
	input, _ := decoded["input"].([]any)
	delete(decoded, "input")
	delete(decoded, "previous_response_id")
	delete(decoded, "client_metadata")
	delete(decoded, "stream_options")
	raw, err := piwire.MarshalWithPreferredOrder(decoded)
	if err != nil {
		return nil, nil, false
	}
	return raw, input, true
}

// inputDelta returns the items beyond the cached baseline
// (previous input followed by the previous response's items), or nil when the new
// input is not an extension of that baseline.
func inputDelta(input []any, cont *wsContinuation) []any {
	lastInput, lastOutput := cont.lastInput, cont.lastResponseItems
	if cont.encodedInput != nil {
		if json.Unmarshal(cont.encodedInput, &lastInput) != nil || json.Unmarshal(cont.encodedResponseItems, &lastOutput) != nil {
			return nil
		}
	}
	baseline := make([]any, 0, len(lastInput)+len(lastOutput))
	baseline = append(baseline, lastInput...)
	baseline = append(baseline, lastOutput...)

	if len(input) < len(baseline) {
		return nil
	}
	for i := range baseline {
		current, previous := input[i], baseline[i]
		if cont.codexBridge.Enabled() {
			// Canonical only projects registered bridge identities and empty markers.
			// The request and raw upstream baseline must remain untouched.
			current = codexbridge.Canonical(current, cont.codexBridge)
			previous = codexbridge.Canonical(previous, cont.codexBridge)
		}
		if !jsonEqual(current, previous) && !jsonEqual(comparableResponseItem(current), comparableResponseItem(previous)) {
			return nil
		}
	}
	return input[len(baseline):]
}

// comparableResponseItem handles clients that rebuild generated items without
// the server's IDs, status and optional response metadata. This projection is
// only for matching: the cached output and outgoing delta remain untouched.
// Reference IDs and unknown item types retain their complete original meaning.
func comparableResponseItem(value any) any {
	item, ok := value.(map[string]any)
	if !ok {
		return value
	}
	switch item["type"] {
	case "message", "reasoning", "function_call", "custom_tool_call":
		view := responseMetadataObject(item)
		delete(view, "id")
		delete(view, "status")
		return view
	default:
		return value
	}
}

func responseMetadataView(value any) any {
	switch item := value.(type) {
	case map[string]any:
		return responseMetadataObject(item)
	case []any:
		out := make([]any, len(item))
		for i, field := range item {
			out[i] = responseMetadataView(field)
		}
		return out
	default:
		return value
	}
}

func responseMetadataObject(item map[string]any) map[string]any {
	out := make(map[string]any, len(item))
	for name, field := range item {
		switch name {
		case "arguments", "input", "output":
			// Tool payloads are opaque. A user field called annotations, a
			// null value or an empty list inside them is still real input.
			out[name] = field
			continue
		}
		if omittedResponseMetadata(name, field) {
			continue
		}
		out[name] = responseMetadataView(field)
	}
	return out
}

func omittedResponseMetadata(name string, field any) bool {
	if name == "annotations" || name == "logprobs" || field == nil {
		return true
	}
	list, ok := field.([]any)
	return ok && len(list) == 0
}

func jsonEqual(a, b any) bool {
	ra, errA := json.Marshal(a)
	rb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(ra, rb)
}

// buildDeltaBody rewrites a full request body into the incremental continuation Pi
// sends on a reused socket. It reports ok=false when the cached state does not apply.
func buildDeltaBody(body []byte, cont *wsContinuation, profiles ...codexbridge.Profile) ([]byte, bool) {
	out, reason := buildDeltaBodyWithReason(body, cont, profiles...)
	return out, reason == "matched"
}

// buildDeltaBodyWithReason preserves the matching rules while reporting why the
// complete request must be retained. No body or mismatched value enters a log.
func buildDeltaBodyWithReason(body []byte, cont *wsContinuation, profiles ...codexbridge.Profile) ([]byte, string) {
	var profile codexbridge.Profile
	if len(profiles) > 0 {
		profile = profiles[0]
	}
	if reason := deltaBaselineReason(cont, profile); reason != "" {
		return nil, reason
	}
	exceptInput, input, ok := bodyExceptInput(body)
	if !ok {
		return nil, "invalid_body"
	}
	if !bytes.Equal(exceptInput, cont.bodyExceptInput) {
		return nil, "options_mismatch"
	}
	var original map[string]any
	if err := json.Unmarshal(body, &original); err != nil {
		return nil, "invalid_body"
	}
	if previous, present := original["previous_response_id"]; present && previous != nil {
		// Explicit continuation is already incremental. Never strip its prefix,
		// even when it happens to equal part of the previous complete input.
		return nil, "explicit_parent"
	}
	delta := inputDelta(input, cont)
	if delta == nil {
		return nil, "history_mismatch"
	}
	return marshalDeltaBody(body, cont.lastResponseID, delta)
}

func deltaBaselineReason(cont *wsContinuation, profile codexbridge.Profile) string {
	if cont == nil || cont.lastResponseID == "" {
		return "no_baseline"
	}
	if !profile.Valid() || !cont.codexBridge.Valid() || profile != cont.codexBridge {
		return "profile_mismatch"
	}
	return ""
}

func marshalDeltaBody(body []byte, previous string, delta []any) ([]byte, string) {
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, "invalid_body"
	}
	decoded["previous_response_id"] = previous
	decoded["input"] = delta
	out, err := piwire.MarshalWithPreferredOrder(decoded)
	if err != nil {
		return nil, "invalid_body"
	}
	return out, "matched"
}

// responseItemsFromTerminal extracts the assistant items a completed response
// produced, excluding tool-output items (matching Pi's continuation state).
// nil means the output is unknown; a non-nil empty slice confirms empty output.
func responseItemsFromTerminal(event map[string]any) []any {
	response, ok := event["response"].(map[string]any)
	if !ok {
		return nil
	}
	output, ok := response["output"].([]any)
	if !ok {
		return nil
	}
	items := make([]any, 0, len(output))
	for _, raw := range output {
		if item, ok := raw.(map[string]any); ok {
			if t, _ := item["type"].(string); t == "function_call_output" || t == "custom_tool_call_output" {
				continue
			}
		}
		items = append(items, raw)
	}
	return items
}
