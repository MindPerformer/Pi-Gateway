package gemini

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"
)

type bridgeTranscript struct {
	steps        []bridgeObj
	instructions []string
	pending      map[string]string
	seen         map[string]bool
	resolve      func(map[string]any) (map[string]any, bool)
	signed       bool
	replayTurn   string
	replayIndex  int
	replaySigned bool
	err          error
}

func newBridgeTranscript(history []bridgeObj, resolve func(map[string]any) (map[string]any, bool)) *bridgeTranscript {
	t := &bridgeTranscript{steps: make([]bridgeObj, 0, len(history)+4), pending: map[string]string{}, seen: map[string]bool{}, resolve: resolve}
	for _, s := range history {
		if err := t.appendStep(s); err != nil {
			t.err = fmt.Errorf("invalid previous Gemini history: %w", err)
			break
		}
	}
	return t
}
func (t *bridgeTranscript) instruct(text string) {
	if text != "" {
		t.instructions = append(t.instructions, text)
	}
}
func (t *bridgeTranscript) appendStep(step bridgeObj) error {
	switch bridgeString(step["type"]) {
	case "thought":
		t.signed = t.signed || bridgeString(step["signature"]) != ""
	case "function_call":
		id, name := bridgeString(step["id"]), bridgeString(step["name"])
		if !t.signed {
			return errors.New("Gemini tool replay requires the original signed thought for this turn")
		}
		if id == "" || name == "" || t.seen[id] || bridgeMap(step["arguments"]) == nil {
			return errors.New("invalid or duplicate Gemini function call")
		}
		t.seen[id] = true
		t.pending[id] = name
	case "function_result":
		id, name := bridgeString(step["call_id"]), bridgeString(step["name"])
		if known, ok := t.pending[id]; !ok || known != name {
			return errors.New("unknown, mismatched or already answered Gemini call_id")
		}
		delete(t.pending, id)
		t.signed = false
		t.replayTurn, t.replayIndex, t.replaySigned = "", -1, false
	case "user_input":
		if len(t.pending) != 0 {
			return errors.New("new user message precedes required Gemini function_call_output")
		}
		t.signed = false
		t.replayTurn, t.replayIndex, t.replaySigned = "", -1, false
	case "model_output":
	default:
		return errors.New("unsupported Gemini history step")
	}
	t.steps = append(t.steps, step)
	return nil
}

// NativeReplayStep attaches the canonical output ID selected by a trusted
// resolver (including when only an opaque gateway reference was supplied).
// The marker is local metadata; it is removed before encoding native input.
func NativeReplayStep(outputID string, step map[string]any) map[string]any {
	if step == nil {
		return nil
	}
	out := maps.Clone(step)
	out["_pi_replay_item"] = outputID
	return out
}

func (t *bridgeTranscript) checkReplayOrigin(item, step bridgeObj, typ string) (bridgeObj, error) {
	id := bridgeString(item["id"])
	if canonical, ok := step["_pi_replay_item"].(string); ok {
		if id != "" && id != canonical {
			return nil, errors.New("Gemini item ID does not match resolved state")
		}
		id = canonical
		step = maps.Clone(step)
		delete(step, "_pi_replay_item")
	}
	prefix := "rs_"
	if typ == "function_call" {
		prefix = "fc_"
	}
	ref, ok := strings.CutPrefix(id, prefix)
	sep := strings.LastIndexByte(ref, '_')
	if !ok || sep < 1 {
		return nil, errors.New("invalid Gemini replay output ID")
	}
	n, err := strconv.Atoi(ref[sep+1:])
	if err != nil || n < 0 {
		return nil, errors.New("invalid Gemini replay output index")
	}
	origin := ref[:sep]
	if t.replayTurn != "" && (t.replayTurn != origin || n <= t.replayIndex) {
		return nil, errors.New("Gemini replayed items do not belong to the same ordered model turn")
	}
	t.replayTurn, t.replayIndex = origin, n
	if typ == "reasoning" && bridgeString(step["signature"]) != "" {
		t.replaySigned = true
	}
	if typ == "function_call" && !t.replaySigned {
		return nil, errors.New("the original signed reasoning must precede the replayed Gemini tool call")
	}
	return step, nil
}

func (t *bridgeTranscript) add(item any) error {
	m := bridgeMap(item)
	if m == nil {
		return errors.New("expected a Responses input item")
	}
	switch typ := bridgeString(m["type"]); typ {
	case "", "message":
		t.appendMessage(bridgeString(m["role"]), m["content"])
		return t.err
	case "function_call_output":
		if status := m["status"]; status != nil && status != "completed" {
			return errors.New("Gemini requires a complete function result")
		}
		id := bridgeString(m["call_id"])
		name, ok := t.pending[id]
		if !ok {
			return errors.New("unknown or already answered Gemini call_id; use the original previous_response_id or replay signed output items")
		}
		value, err := bridgeResult(m["output"])
		if err != nil {
			return err
		}
		return t.appendStep(bridgeObj{"type": "function_result", "call_id": id, "name": name, "result": value})
	case "reasoning", "function_call":
		if status := m["status"]; status != nil && status != "completed" {
			return errors.New("incomplete Gemini output cannot be replayed as a completed turn")
		}
		var step bridgeObj
		if t.resolve != nil {
			state, ok := t.resolve(m)
			if ok {
				step = state
			}
		}
		if step == nil {
			return errors.New("original Gemini replay state is unavailable for this output item; use a matching previous_response_id")
		}
		var err error
		step, err = t.checkReplayOrigin(m, step, typ)
		if err != nil {
			return err
		}
		if typ == "reasoning" {
			if step["type"] != "thought" {
				return errors.New("Gemini reason item does not match original output")
			}
		} else {
			args, ok := bridgeJSONObj(bridgeString(m["arguments"]))
			if step["type"] != "function_call" || bridgeString(m["call_id"]) != bridgeString(step["id"]) || bridgeString(m["name"]) != bridgeString(step["name"]) || !ok || !bridgeSameJSON(args, step["arguments"]) {
				return errors.New("Gemini function call does not match original signed output")
			}
		}
		return t.appendStep(step)
	default:
		return fmt.Errorf("unsupported Gemini input item type %q", typ)
	}
}
func (t *bridgeTranscript) appendMessage(role string, raw any) {
	if t.err != nil {
		return
	}
	switch role {
	case "user", "assistant", "system", "developer":
	default:
		t.err = errors.New("unsupported Gemini message role")
		return
	}
	p, err := bridgeContent(raw, role == "user")
	if err != nil {
		t.err = err
		return
	}
	if role == "system" || role == "developer" {
		t.instruct(bridgeInstructionText(p))
		return
	}
	typ := "user_input"
	if role == "assistant" {
		typ = "model_output"
	}
	t.err = t.appendStep(bridgeObj{"type": typ, "content": p})
}

func bridgeContent(raw any, allowImage bool) ([]bridgeObj, error) {
	if s, ok := raw.(string); ok {
		return []bridgeObj{{"type": "text", "text": s}}, nil
	}
	items, ok := bridgeList(raw)
	if !ok || len(items) == 0 {
		return nil, errors.New("content must be text or a nonempty content array")
	}
	parts := make([]bridgeObj, 0, len(items))
	for _, v := range items {
		m := bridgeMap(v)
		switch bridgeString(m["type"]) {
		case "text", "input_text", "output_text":
			s, ok := m["text"].(string)
			if !ok {
				return nil, errors.New("text content is missing text")
			}
			parts = append(parts, bridgeObj{"type": "text", "text": s})
		case "input_image":
			if !allowImage {
				return nil, errors.New("Gemini accepts images only in user messages or function results")
			}
			if m["file_id"] != nil {
				return nil, errors.New("Gemini image file references are unsupported; use inline image data")
			}
			if detail := bridgeString(m["detail"]); detail != "" && detail != "auto" {
				return nil, errors.New("Gemini Interactions does not support explicit image detail")
			}
			image, err := bridgeImage(bridgeString(m["image_url"]))
			if err != nil {
				return nil, err
			}
			parts = append(parts, image)
		default:
			return nil, errors.New("unsupported Gemini content part; expected text or inline image")
		}
	}
	return parts, nil
}
func bridgeImage(s string) (bridgeObj, error) {
	meta, data, ok := strings.Cut(s, ",")
	if !ok || !strings.HasPrefix(meta, "data:image/") || !strings.HasSuffix(meta, ";base64") || data == "" {
		return nil, errors.New("Gemini image_url must be an inline base64 image data URL")
	}
	mime := strings.TrimSuffix(strings.TrimPrefix(meta, "data:"), ";base64")
	switch mime {
	case "image/png", "image/jpeg", "image/webp", "image/heic", "image/heif", "image/gif":
	default:
		return nil, errors.New("unsupported Gemini inline image media type")
	}
	if _, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(data))); err != nil {
		return nil, errors.New("invalid inline image base64")
	}
	return bridgeObj{"type": "image", "mime_type": mime, "data": data}, nil
}
func bridgeResult(raw any) (any, error) {
	if s, ok := raw.(string); ok {
		return s, nil
	}
	p, err := bridgeContent(raw, true)
	if err != nil {
		return nil, err
	}
	var texts []string
	var imgs []bridgeObj
	for _, c := range p {
		if c["type"] == "text" {
			texts = append(texts, bridgeString(c["text"]))
		} else {
			imgs = append(imgs, c)
		}
	}
	text := strings.Join(texts, "\n")
	if len(imgs) == 0 {
		return text, nil
	}
	var out []bridgeObj
	if text != "" {
		out = append(out, bridgeObj{"type": "text", "text": text})
	}
	return append(out, imgs...), nil
}

// PersistentInstructions returns only developer/system messages supplied as
// part of conversation input. Responses top-level instructions affect the
// current request only and do not transfer across previous_response_id. Call
// with the unmodified current request and its authenticated parent's context.
func PersistentInstructions(req map[string]any, previous string) (string, error) {
	var parts []string
	if previous != "" {
		parts = append(parts, previous)
	}
	items, _ := bridgeList(req["input"])
	for i, item := range items {
		m := bridgeMap(item)
		role := bridgeString(m["role"])
		typ := bridgeString(m["type"])
		if (typ != "" && typ != "message") || (role != "developer" && role != "system") {
			continue
		}
		p, err := bridgeContent(m["content"], false)
		if err != nil {
			return "", fmt.Errorf("input[%d] instructions: %w", i, err)
		}
		if text := bridgeInstructionText(p); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

func bridgeInstructionText(parts []bridgeObj) string {
	texts := make([]string, 0, len(parts))
	for _, c := range parts {
		texts = append(texts, bridgeString(c["text"]))
	}
	return strings.Join(texts, "\n")
}

// WithPreviousInstructions prepends retained developer context to a detached
// view of input. It never mutates the public request or passes any private
// fields to Google. Call only after authenticating the parent account/key/model.
// If input is invalid, preserve it so BuildRequest reports the actual error.
func WithPreviousInstructions(req map[string]any, previous string) map[string]any {
	if previous == "" {
		return req
	}
	var input []any
	switch v := req["input"].(type) {
	case nil:
	case string:
		input = []any{bridgeObj{"role": "user", "content": v}}
	default:
		a, ok := bridgeList(v)
		if !ok {
			return req
		}
		input = a
	}
	next := make([]any, 0, len(input)+1)
	next = append(next, bridgeObj{"role": "developer", "content": previous})
	c := maps.Clone(req)
	c["input"] = append(next, input...)
	return c
}
