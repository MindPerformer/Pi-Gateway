package api

import (
	"bytes"
	"encoding/json"
)

// Codex deserializes the whole native catalog as one response: a single
// ID-only ChatGPT or supplemental row can hide all real model descriptors.
// Preserve legacy ID-only catalogs, but don't mix those rows into a catalog
// that can actually be consumed natively. The OpenAI list is not affected.
func keepNativeCodexEntries(entries []map[string]json.RawMessage) []map[string]json.RawMessage {
	var native []map[string]json.RawMessage
	for _, e := range entries {
		if isNativeCodexEntry(e) {
			native = append(native, e)
		}
	}
	if len(native) == 0 {
		return entries
	}
	return native
}

// Check required fields without synthesizing prompts, capabilities, or
// enumerated values. Leave additional upstream fields untouched.
func isNativeCodexEntry(e map[string]json.RawMessage) bool {
	var slug, name, shell, visibility string
	var priority *int64
	var verbosity *bool
	var levels, tools []json.RawMessage
	var truncation *struct {
		Mode  string `json:"mode"`
		Limit *int64 `json:"limit"`
	}
	if json.Unmarshal(e["slug"], &slug) != nil || slug == "" ||
		json.Unmarshal(e["display_name"], &name) != nil || name == "" ||
		json.Unmarshal(e["shell_type"], &shell) != nil || shell == "" ||
		json.Unmarshal(e["visibility"], &visibility) != nil || visibility == "" ||
		json.Unmarshal(e["priority"], &priority) != nil || priority == nil ||
		json.Unmarshal(e["supported_in_api"], &verbosity) != nil || verbosity == nil {
		return false
	}
	verbosity = nil
	if json.Unmarshal(e["support_verbosity"], &verbosity) != nil || verbosity == nil ||
		json.Unmarshal(e["supported_reasoning_levels"], &levels) != nil || levels == nil ||
		json.Unmarshal(e["experimental_supported_tools"], &tools) != nil || tools == nil ||
		json.Unmarshal(e["truncation_policy"], &truncation) != nil || truncation == nil || truncation.Mode == "" || truncation.Limit == nil {
		return false
	}
	if codexInstructionString(e["base_instructions"]) {
		return true
	}
	var messages map[string]json.RawMessage
	return json.Unmarshal(e["model_messages"], &messages) == nil && codexInstructionString(messages["instructions_template"])
}

func codexInstructionString(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '"'
}
