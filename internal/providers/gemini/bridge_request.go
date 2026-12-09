// This adapter targets Google's plan-quota Interactions API, not generateContent.
// Wire behavior is pinned to earendil-works/pi#12614 (5365e773).
package gemini

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

type bridgeObj = map[string]any

// ModelSpec describes an upstream model (not a public alias).
type ModelSpec struct {
	ID, Name                       string
	ThinkingLevels                 []string
	ContextWindow, MaxOutputTokens int
}

// Plan model availability and capabilities come from a single source. The
// plan has no account model-list endpoint; this is not a prepaid API catalog.
var bridgePlanModels = [...]ModelSpec{
	{ID: "gemini-3.5-flash-lite", Name: "Gemini 3.5 Flash-Lite", ThinkingLevels: []string{"minimal", "low", "medium", "high"}, ContextWindow: 1048576, MaxOutputTokens: 65536},
	{ID: "gemini-4-carbon", Name: "Gemini 4 Carbon", ThinkingLevels: []string{"low", "medium", "high"}, ContextWindow: 1048576, MaxOutputTokens: 65536},
	{ID: "gemini-4-hydrogen", Name: "Gemini 4 Hydrogen", ThinkingLevels: []string{"low", "medium", "high", "xhigh"}, ContextWindow: 1048576, MaxOutputTokens: 65536},
	{ID: "gemini-4-neon", Name: "Gemini 4 Neon", ThinkingLevels: []string{"low", "medium", "high", "xhigh"}, ContextWindow: 1048576, MaxOutputTokens: 65536},
}

// Catalog returns a detached copy: UI and account filters cannot change routing.
func Catalog() []ModelSpec {
	out := slices.Clone(bridgePlanModels[:])
	for i := range out {
		out[i].ThinkingLevels = slices.Clone(out[i].ThinkingLevels)
	}
	return out
}

func bridgeSpec(id string) (ModelSpec, bool) {
	for _, m := range bridgePlanModels {
		if m.ID == id {
			return m, true
		}
	}
	return ModelSpec{}, false
}

// SupportedThinkingLevel reports exact support for provider-native rule
// overrides. The caller should not silently clamp an explicit native rule.
func SupportedThinkingLevel(modelID, level string) bool {
	m, ok := bridgeSpec(modelID)
	return ok && slices.Contains(m.ThinkingLevels, level)
}

func bridgeLevel(m ModelSpec, req string) (string, error) {
	if req == "" || req == "none" {
		req = "off"
	}
	all := []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
	pos := slices.Index(all, req)
	if pos < 0 {
		return "", errors.New("unsupported reasoning.effort for Gemini Interactions")
	}
	// Pi clamps upward first, then down if no stronger level is supported.
	for _, n := range all[pos:] {
		if slices.Contains(m.ThinkingLevels, n) {
			return n, nil
		}
	}
	return m.ThinkingLevels[len(m.ThinkingLevels)-1], nil
}

func bridgeString(v any) string { s, _ := v.(string); return s }
func bridgeMap(v any) bridgeObj { m, _ := v.(map[string]any); return m }
func bridgeList(v any) ([]any, bool) {
	switch a := v.(type) {
	case []any:
		return a, true
	case []map[string]any:
		v := make([]any, len(a))
		for i := range a {
			v[i] = a[i]
		}
		return v, true
	case []string:
		v := make([]any, len(a))
		for i := range a {
			v[i] = a[i]
		}
		return v, true
	default:
		return nil, false
	}
}
func bridgeInt(v any) (int, bool) {
	switch n := v.(type) {
	case json.Number:
		i, e := strconv.Atoi(n.String())
		return i, e == nil && i >= 0
	case float64:
		if math.IsNaN(n) || n < 0 || n >= float64(math.MaxInt) || n != math.Trunc(n) {
			return 0, false
		}
		return int(n), true
	case int:
		return n, n >= 0
	case int64:
		if n < 0 || uint64(n) > math.MaxInt {
			return 0, false
		}
		return int(n), true
	}
	return 0, false
}

func bridgeJSONObj(text string) (bridgeObj, bool) {
	var m bridgeObj
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	if err := d.Decode(&m); err != nil || m == nil || strings.Trim(text[d.InputOffset():], " \t\r\n") != "" {
		return nil, false
	}
	return m, true
}

func bridgeSameJSON(a, b any) bool {
	x, err := json.Marshal(a)
	if err != nil {
		return false
	}
	y, err := json.Marshal(b)
	return err == nil && bytes.Equal(x, y)
}

// BuildRequest translates public Responses input into a full native transcript.
// history, if any, is the original native input and output of a previous turn
// already authenticated to the same key, Google account and upstream model.
// No ID, thought signature, OAuth credential or vendor passthrough field from
// client JSON is copied into a native thought. Input steps are []map[string]any.
func BuildRequest(req map[string]any, history []map[string]any) (map[string]any, error) {
	return BuildRequestWithReplay(req, history, nil)
}

// BuildRequestWithReplay additionally accepts a trusted server-side native item
// resolver for clients that replay Responses output in their input (no parent
// response ID). The caller must scope every lookup exactly as it does history.
// A tool loop requires verified native output, even when the original call was unsigned.
func BuildRequestWithReplay(req map[string]any, history []map[string]any, resolve func(map[string]any) (map[string]any, bool)) (map[string]any, error) {
	m, ok := bridgeSpec(bridgeString(req["model"]))
	if !ok {
		return nil, errors.New("unknown Gemini Interactions model")
	}
	if err := validateBridgeOptions(req); err != nil {
		return nil, err
	}
	if p := req["previous_response_id"]; p != nil && (bridgeString(p) == "" || history == nil) {
		return nil, errors.New("previous_response_id has no trusted Gemini history")
	}
	level := ""
	if v := req["reasoning"]; v != nil {
		r := bridgeMap(v)
		if r == nil {
			return nil, errors.New("reasoning must be an object")
		}
		for k, a := range r {
			if a == nil {
				continue
			}
			switch k {
			case "effort":
				var ok bool
				level, ok = a.(string)
				if !ok {
					return nil, errors.New("reasoning.effort must be a string")
				}
			case "summary", "generate_summary":
				if a != "auto" {
					return nil, errors.New("Gemini supports reasoning.summary=auto only")
				}
			default:
				return nil, fmt.Errorf("unsupported Gemini reasoning option: %s", k)
			}
		}
	}
	nativeLevel, err := bridgeLevel(m, level)
	if err != nil {
		return nil, err
	}
	gc := bridgeObj{"thinking_level": nativeLevel, "thinking_summaries": "auto"}
	if v := req["max_output_tokens"]; v != nil {
		n, ok := bridgeInt(v)
		if !ok || n < 1 || n > m.MaxOutputTokens {
			return nil, fmt.Errorf("max_output_tokens must be an integer from 1 to %d", m.MaxOutputTokens)
		}
		gc["max_output_tokens"] = n
	}
	tools, err := bridgeToolDecls(req["tools"])
	if err != nil {
		return nil, err
	}
	tools, choice, err := bridgeToolChoice(req["tool_choice"], tools)
	if err != nil {
		return nil, err
	}
	if choice != "" && len(tools) > 0 {
		gc["tool_choice"] = choice
	}
	if v := req["parallel_tool_calls"]; v != nil {
		parallel, ok := v.(bool)
		if !ok {
			return nil, errors.New("parallel_tool_calls must be boolean")
		}
		if !parallel && len(tools) > 0 && choice != "none" {
			return nil, errors.New("parallel_tool_calls=false cannot be enforced by Gemini Interactions")
		}
	}

	t := newBridgeTranscript(history, resolve)
	if t.err != nil {
		return nil, t.err
	}
	if v := req["instructions"]; v != nil {
		s, ok := v.(string)
		if !ok {
			return nil, errors.New("instructions must be a string")
		}
		t.instruct(s)
	}
	switch v := req["input"].(type) {
	case string:
		t.appendMessage("user", v)
	case nil:
		if history == nil {
			return nil, errors.New("Gemini requires input")
		}
	default:
		items, ok := bridgeList(v)
		if !ok {
			return nil, errors.New("input must be a string or item array")
		}
		for i, v := range items {
			if err := t.add(v); err != nil {
				return nil, fmt.Errorf("input[%d]: %w", i, err)
			}
		}
	}
	if t.err != nil {
		return nil, t.err
	}
	if len(t.steps) == 0 {
		return nil, errors.New("Gemini requires at least one conversation step")
	}
	if len(t.pending) != 0 {
		return nil, errors.New("missing function_call_output for a Gemini function call")
	}
	body := bridgeObj{"model": m.ID, "store": false, "stream": true, "input": t.steps, "generation_config": gc}
	if len(t.instructions) > 0 {
		body["system_instruction"] = strings.Join(t.instructions, "\n\n")
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	return body, nil
}

func validateBridgeOptions(req bridgeObj) error {
	for k, v := range req {
		if v == nil {
			continue
		}
		switch k {
		case "model", "input", "instructions", "max_output_tokens", "tools", "tool_choice", "parallel_tool_calls", "reasoning",
			"stream", "store", "previous_response_id", "metadata", "user", "client_metadata", "safety_identifier", "prompt_cache_key":
			// Gateway-local identity, transport and correlation options never go upstream.
		case "include":
			a, ok := bridgeList(v)
			if !ok {
				return errors.New("include must be an array")
			}
			for _, f := range a {
				if bridgeString(f) != "reasoning.encrypted_content" {
					return errors.New("unsupported Gemini include field")
				}
			}
			// Reasoning item IDs can be replayed via trusted gateway state. A
			// provider signature is not OpenAI ciphertext and is never returned.
		case "text":
			opts := bridgeMap(v)
			if opts == nil {
				return errors.New("text must be an object")
			}
			for field, opt := range opts {
				if opt == nil {
					continue
				}
				format := bridgeMap(opt)
				if field != "format" || len(format) != 1 || format["type"] != "text" {
					return errors.New("Gemini Interactions supports plain text output only")
				}
			}
		case "truncation":
			if bridgeString(v) != "disabled" {
				return errors.New("Gemini Interactions does not implement automatic truncation")
			}
		case "service_tier":
			if v != "auto" && v != "default" {
				return errors.New("unsupported Gemini service_tier")
			}
		case "background":
			if b, ok := v.(bool); !ok || b {
				return errors.New("Gemini background responses are unsupported")
			}
		default:
			return fmt.Errorf("unsupported Gemini Responses option: %s", k)
		}
	}
	return nil
}

func bridgeToolDecls(v any) ([]bridgeObj, error) {
	if v == nil {
		return nil, nil
	}
	a, ok := bridgeList(v)
	if !ok {
		return nil, errors.New("tools must be an array")
	}
	tools := make([]bridgeObj, 0, len(a))
	names := map[string]bool{}
	for _, raw := range a {
		tool := bridgeMap(raw)
		if bridgeString(tool["type"]) != "function" {
			return nil, errors.New("Gemini Interactions supports function tools only")
		}
		for k, val := range tool {
			switch k {
			case "type", "name", "description", "parameters", "strict":
			case "defer_loading":
				if deferred, ok := val.(bool); !ok || deferred {
					return nil, errors.New("Gemini Interactions does not support deferred tool loading")
				}
			default:
				return nil, fmt.Errorf("unsupported Gemini function declaration option: %s", k)
			}
		}
		name := bridgeString(tool["name"])
		if name == "" || names[name] {
			return nil, errors.New("function name is missing or duplicated")
		}
		names[name] = true
		if v := tool["strict"]; v != nil {
			strict, ok := v.(bool)
			if !ok || strict {
				return nil, errors.New("Gemini Interactions cannot guarantee strict function schemas")
			}
		}
		out := bridgeObj{"type": "function", "name": name}
		if v := tool["description"]; v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, errors.New("tool description must be a string")
			}
			out["description"] = s
		}
		params := tool["parameters"]
		if params == nil {
			params = bridgeObj{"type": "object", "properties": bridgeObj{}}
		}
		if bridgeMap(params) == nil {
			return nil, errors.New("function parameters must be a JSON schema object")
		}
		out["parameters"] = params
		tools = append(tools, out)
	}
	return tools, nil
}
func bridgeToolChoice(v any, tools []bridgeObj) ([]bridgeObj, string, error) {
	if v == nil {
		return tools, "", nil
	}
	if named := bridgeMap(v); named != nil && named["type"] == "function" {
		name := bridgeString(named["name"])
		for _, t := range tools {
			if t["name"] == name {
				return []bridgeObj{t}, "any", nil
			}
		}
		return nil, "", errors.New("tool_choice names an undeclared function")
	}
	switch bridgeString(v) {
	case "auto", "none":
		return tools, bridgeString(v), nil
	case "required":
		if len(tools) > 0 {
			return tools, "any", nil
		}
	}
	return nil, "", errors.New("unsupported or unsatisfiable Gemini tool_choice")
}
