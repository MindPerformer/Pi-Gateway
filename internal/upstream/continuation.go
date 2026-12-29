package upstream

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"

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
	// The full previous input can contain tens of MiB of inline media. Store
	// only its canonical ordered digest and item count; keep generated output
	// separately because some clients legitimately strip response metadata.
	inputDigest          [sha256.Size]byte
	inputCount           int
	encodedResponseItems []byte
}

// digestInput fingerprints each complete item, including image bytes, opaque
// tool payloads and numbers. Encode terminates each value with a newline,
// which cannot occur unescaped within a compact JSON value.
func digestInput(items []any) ([sha256.Size]byte, bool) {
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, item := range items {
		if enc.Encode(item) != nil {
			return [sha256.Size]byte{}, false
		}
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum, true
}

func (c *wsContinuation) size() int64 {
	if c.encodedResponseItems == nil {
		digest, ok := digestInput(c.lastInput)
		output, err := json.Marshal(c.lastResponseItems)
		if !ok || err != nil {
			return 1 << 62 // Never publish a partial fingerprint.
		}
		c.inputCount, c.inputDigest, c.encodedResponseItems = len(c.lastInput), digest, output
		c.lastInput, c.lastResponseItems = nil, nil
	}
	return int64(len(c.bodyExceptInput) + len(c.inputDigest) + 8 + len(c.encodedResponseItems) + len(c.lastResponseID))
}

func decodeContinuationBody(body []byte) (map[string]any, bool) {
	var decoded map[string]any
	d := json.NewDecoder(bytes.NewReader(body))
	// Do not round opaque payload integers (e.g. different IDs above 2^53)
	// into an apparently identical history or change a new item's value.
	d.UseNumber()
	if d.Decode(&decoded) != nil || decoded == nil || d.Decode(new(any)) != io.EOF {
		return nil, false
	}
	return decoded, true
}

func bodyExceptInput(body []byte) ([]byte, []any, bool) {
	decoded, ok := decodeContinuationBody(body)
	if !ok {
		return nil, nil, false
	}
	return continuationShape(decoded)
}

func continuationShape(decoded map[string]any) ([]byte, []any, bool) {
	input, ok := decoded["input"].([]any)
	if !ok {
		return nil, nil, false // A scalar or absent input is not an empty prefix.
	}
	options := make(map[string]any, len(decoded))
	for k, v := range decoded {
		switch k {
		case "input", "previous_response_id", "client_metadata", "stream_options":
		default:
			options[k] = v
		}
	}
	raw, err := piwire.MarshalWithPreferredOrder(options)
	return raw, input, err == nil
}

// Only the upstream-generated output may match its known response-metadata
// projection. The earlier request prefix itself must be semantically identical.
func inputDelta(input []any, cont *wsContinuation) ([]any, string) {
	output := cont.lastResponseItems
	count, want := cont.inputCount, cont.inputDigest
	if cont.encodedResponseItems == nil {
		var ok bool
		count = len(cont.lastInput)
		want, ok = digestInput(cont.lastInput)
		if !ok {
			return nil, "baseline_invalid"
		}
	} else {
		d := json.NewDecoder(bytes.NewReader(cont.encodedResponseItems))
		d.UseNumber()
		if d.Decode(&output) != nil {
			return nil, "baseline_invalid"
		}
	}
	if len(input) < count || len(input)-count < len(output) {
		return nil, "history_length_mismatch"
	}
	got, ok := digestInput(input[:count])
	if !ok || got != want {
		return nil, "input_prefix_mismatch"
	}
	for i, previous := range output {
		current := input[count+i]
		if cont.codexBridge.Enabled() {
			current = codexbridge.Canonical(current, cont.codexBridge)
			previous = codexbridge.Canonical(previous, cont.codexBridge)
		}
		if !generatedResponseItemsMatch(current, previous) {
			return nil, "generated_output_mismatch"
		}
	}
	return input[count+len(output):], ""
}

// A client may replay generated items without the response's bookkeeping.
// This comparison is directional: only known fields omitted by the client
// are projected out of the prior output, never fields added or changed by it.
func generatedResponseItemsMatch(current, previous any) bool {
	if jsonEqual(current, previous) {
		return true
	}
	old, oldOK := previous.(map[string]any)
	next, nextOK := current.(map[string]any)
	if !oldOK || !nextOK {
		return false
	}
	switch old["type"] {
	case "message", "reasoning", "function_call", "custom_tool_call":
	default:
		return false
	}
	if old["type"] != next["type"] {
		return false
	}
	oldView := comparableResponseItem(old).(map[string]any)
	nextView := comparableResponseItem(next)
	const passthroughKey = "internal_chat_message_metadata_passthrough"
	passthrough, _ := old[passthroughKey].(map[string]any)
	turnID, _ := passthrough["turn_id"].(string)
	for _, key := range []string{"metadata", passthroughKey} {
		before, had := old[key]
		after, has := next[key]
		if has {
			// Preserve the existing treatment of absent/null/empty-list fields,
			// but never accept a changed populated object.
			if (!had || omittedResponseMetadata(key, before)) && omittedResponseMetadata(key, after) {
				continue
			}
			if !had || !jsonEqual(before, after) {
				return false
			}
			continue
		}
		if !had || omittedResponseMetadata(key, before) {
			continue
		}
		switch key {
		case "metadata":
			// The observed server output duplicates turn_id in both fields.
			// Unknown application metadata must still match exactly.
			meta, _ := before.(map[string]any)
			if turnID == "" || len(meta) != 1 || meta["turn_id"] != turnID {
				return false
			}
		case passthroughKey:
			if !knownTurnPassthrough(passthrough, turnID) {
				return false
			}
		}
		delete(oldView, key)
	}
	return jsonEqual(nextView, oldView)
}

// Accept only the known server-owned turn identifier and optional timestamp.
// Do not suppress arbitrary fields from the passthrough object.
func knownTurnPassthrough(value map[string]any, turnID string) bool {
	if turnID == "" {
		return false
	}
	if len(value) == 1 {
		return true
	}
	if len(value) != 2 {
		return false
	}
	switch value["create_time"].(type) {
	case json.Number, float64:
		return true
	default:
		return false
	}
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
	original, ok := decodeContinuationBody(body)
	if !ok {
		return nil, "invalid_body"
	}
	exceptInput, input, ok := continuationShape(original)
	if !ok {
		return nil, "invalid_body"
	}
	if !bytes.Equal(exceptInput, cont.bodyExceptInput) {
		return nil, "options_mismatch"
	}
	if previous, present := original["previous_response_id"]; present && previous != nil {
		// Explicit continuation is already incremental. Never strip its prefix,
		// even when it happens to equal part of the previous complete input.
		return nil, "explicit_parent"
	}
	delta, reason := inputDelta(input, cont)
	if reason != "" {
		return nil, reason
	}
	return marshalDeltaBody(original, cont.lastResponseID, delta)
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

func marshalDeltaBody(decoded map[string]any, previous string, delta []any) ([]byte, string) {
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
func responseItemsFromTerminal(raw []byte) []any {
	// Decode only output and keep exact JSON numbers, independent of the
	// general-purpose event map used for stream delivery and usage reporting.
	var event struct{ Response struct{ Output []any } }
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&event) != nil || event.Response.Output == nil {
		return nil
	}
	output := event.Response.Output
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
