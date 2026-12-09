package gemini

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const bridgeMaxStreamBytes = 32 << 20
const bridgeMaxItems = 8192

func (d *Decoder) addBytes(n int) error {
	if n > bridgeMaxStreamBytes-d.size {
		return errors.New("Gemini response exceeds in-memory stream limit")
	}
	d.size += n
	return nil
}

func (d *Decoder) start(wire int, s bridgeObj) error {
	if len(d.ordered) >= bridgeMaxItems {
		return errors.New("Gemini response has too many output items")
	}
	b := &bridgeBlock{kind: bridgeString(s["type"]), n: len(d.ordered), status: "in_progress"}
	prefix := ""
	switch b.kind {
	case "model_output":
		prefix = "msg"
	case "thought":
		prefix = "rs"
		if sig := bridgeString(s["signature"]); sig != "" {
			if err := d.addBytes(len(sig)); err != nil {
				return err
			}
			b.sig.WriteString(sig)
		}
	case "function_call":
		prefix = "fc"
		b.name = bridgeString(s["name"])
		b.callID = bridgeString(s["id"])
		if b.name == "" || b.callID == "" || d.callIDs[b.callID] {
			return errors.New("Gemini tool call has missing name or missing/duplicate call id")
		}
		d.callIDs[b.callID] = true
		if a := s["arguments"]; a != nil {
			b.firstArgs = bridgeMap(a)
			if b.firstArgs == nil {
				return errors.New("Gemini function call initial arguments are not an object")
			}
		}
	default:
		return errors.New("unsupported Gemini output step type")
	}
	b.id = fmt.Sprintf("%s_%s_%d", prefix, strings.TrimPrefix(d.id, "resp_"), b.n)
	d.ordered = append(d.ordered, b)
	d.byWireIndex[wire] = b
	item := b.item()
	if b.kind == "model_output" {
		item["content"] = []any{}
	}
	if err := d.send("response.output_item.added", bridgeObj{"output_index": b.n, "item": item}); err != nil {
		return err
	}
	switch b.kind {
	case "model_output":
		if err := d.send("response.content_part.added", b.event(bridgeObj{"content_index": 0, "part": b.textPart()})); err != nil {
			return err
		}
		return d.initialTextParts(b, s["content"])
	case "thought":
		return d.initialTextParts(b, s["summary"])
	default:
		return nil
	}
}

func (d *Decoder) initialTextParts(b *bridgeBlock, v any) error {
	if v == nil {
		return nil
	}
	parts, ok := bridgeList(v)
	if !ok {
		return errors.New("Gemini output content/summary must be an array")
	}
	for _, p := range parts {
		part := bridgeMap(p)
		if part["type"] != "text" {
			return errors.New("unsupported Gemini output content part")
		}
		s, ok := part["text"].(string)
		if !ok {
			return errors.New("Gemini text part is missing text")
		}
		if err := d.text(b, s); err != nil {
			return err
		}
	}
	return nil
}
func (d *Decoder) text(b *bridgeBlock, s string) error {
	if s == "" {
		return nil
	}
	if err := d.addBytes(len(s)); err != nil {
		return err
	}
	if b.kind == "thought" && !b.summary {
		b.summary = true
		if err := d.send("response.reasoning_summary_part.added", b.event(bridgeObj{"summary_index": 0, "part": b.summaryPart()})); err != nil {
			return err
		}
	}
	b.txt.WriteString(s)
	if b.kind == "thought" {
		return d.send("response.reasoning_summary_text.delta", b.event(bridgeObj{"summary_index": 0, "delta": s}))
	}
	return d.send("response.output_text.delta", b.event(bridgeObj{"content_index": 0, "delta": s, "logprobs": []any{}}))
}

func (d *Decoder) delta(b *bridgeBlock, m bridgeObj) error {
	switch typ := bridgeString(m["type"]); {
	case b.kind == "model_output" && typ == "text":
		s, ok := m["text"].(string)
		if !ok {
			return errors.New("invalid Gemini text delta")
		}
		return d.text(b, s)
	case b.kind == "thought" && typ == "thought_summary":
		p := bridgeMap(m["content"])
		s, ok := p["text"].(string)
		if p["type"] != "text" || !ok {
			return errors.New("invalid Gemini thought summary delta")
		}
		return d.text(b, s)
	case b.kind == "thought" && typ == "thought_signature":
		s, ok := m["signature"].(string)
		if !ok {
			return errors.New("invalid Gemini thought signature delta")
		}
		if err := d.addBytes(len(s)); err != nil {
			return err
		}
		b.sig.WriteString(s)
		return nil
	case b.kind == "function_call" && typ == "arguments_delta":
		s, ok := m["arguments"].(string)
		if !ok {
			return errors.New("invalid Gemini tool argument delta")
		}
		if s == "" {
			return nil
		}
		if err := d.addBytes(len(s)); err != nil {
			return err
		}
		b.args.WriteString(s)
		return d.send("response.function_call_arguments.delta", b.event(bridgeObj{"delta": s}))
	default:
		return errors.New("unsupported or mismatched Gemini step delta")
	}
}

func (d *Decoder) stop(b *bridgeBlock, partial bool) error {
	switch b.kind {
	case "model_output":
		if err := d.send("response.output_text.done", b.event(bridgeObj{"content_index": 0, "text": b.txt.String(), "logprobs": []any{}})); err != nil {
			return err
		}
		if err := d.send("response.content_part.done", b.event(bridgeObj{"content_index": 0, "part": b.textPart()})); err != nil {
			return err
		}
	case "thought":
		if b.summary {
			if err := d.send("response.reasoning_summary_text.done", b.event(bridgeObj{"summary_index": 0, "text": b.txt.String()})); err != nil {
				return err
			}
			if err := d.send("response.reasoning_summary_part.done", b.event(bridgeObj{"summary_index": 0, "part": b.summaryPart()})); err != nil {
				return err
			}
		}
	case "function_call":
		if !partial {
			if b.args.Len() == 0 {
				if b.firstArgs == nil {
					b.firstArgs = bridgeObj{}
				}
				enc, err := json.Marshal(b.firstArgs)
				if err != nil {
					return errors.New("invalid Gemini tool arguments")
				}
				if err := d.addBytes(len(enc)); err != nil {
					return err
				}
				b.args.Write(enc)
				if err := d.send("response.function_call_arguments.delta", b.event(bridgeObj{"delta": string(enc)})); err != nil {
					return err
				}
			}
			var ok bool
			b.parsed, ok = bridgeJSONObj(b.args.String())
			if !ok {
				return errors.New("Gemini tool argument deltas did not form a JSON object")
			}
			if err := d.send("response.function_call_arguments.done", b.event(bridgeObj{"arguments": b.args.String(), "name": b.name})); err != nil {
				return err
			}
		}
	}
	b.status = "completed"
	if partial {
		b.status = "incomplete"
	}
	return d.send("response.output_item.done", bridgeObj{"output_index": b.n, "item": b.item()})
}
