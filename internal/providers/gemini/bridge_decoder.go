package gemini

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// Decoder consumes one native SSE stream. Never reuse across requests or share
// across goroutines. respID is a gateway-generated ID in the caller's scope;
// model is the *public* model name, not necessarily the upstream identifier.
type Decoder struct {
	// FilterEvent optionally applies trusted, Gemini-scoped native rules before
	// conversion. A nil replacement is not an implicit terminal or success.
	FilterEvent                func(map[string]any) (map[string]any, error)
	id, model, status          string
	created                    int64
	ordered                    []*bridgeBlock
	byWireIndex                map[int]*bridgeBlock
	callIDs                    map[string]bool
	usage, failure, incomplete bridgeObj
	seq                        int
	size                       int
	started, sinkFailed        bool
	emit                       func(map[string]any) error
}

type bridgeBlock struct {
	kind, id, callID, name, status string
	n                              int
	txt, sig, args                 strings.Builder
	firstArgs, parsed              bridgeObj
	summary                        bool
}

func NewDecoder(respID, model string) *Decoder {
	return &Decoder{id: respID, model: model, status: "in_progress", created: time.Now().Unix(), byWireIndex: map[int]*bridgeBlock{}, callIDs: map[string]bool{}}
}

func (d *Decoder) send(typ string, fields bridgeObj) error {
	if fields == nil {
		fields = bridgeObj{}
	}
	fields["type"] = typ
	fields["sequence_number"] = d.seq
	d.seq++
	if d.emit == nil {
		return nil
	}
	err := d.emit(fields)
	if err != nil {
		d.sinkFailed = true
	}
	return err
}

// Response returns the aggregate Responses object. No Google thought signature
// or raw provider reasoning content is exposed in either this object or SSE.
func (d *Decoder) Response() map[string]any {
	output := make([]any, 0, len(d.ordered))
	for _, b := range d.ordered {
		output = append(output, b.item())
	}
	r := bridgeObj{"object": "response", "id": d.id, "model": d.model, "created_at": d.created, "status": d.status, "output": output, "error": nil, "incomplete_details": nil, "usage": nil}
	if d.usage != nil {
		r["usage"] = d.usage
	}
	if d.failure != nil {
		r["error"] = d.failure
	}
	if d.incomplete != nil {
		r["incomplete_details"] = d.incomplete
	}
	return r
}

// OutputSteps returns private replay state after a successful complete turn,
// index-aligned with Response()["output"]. Treat as sensitive, never log or
// send directly to either peer. Failed/interrupted/length-limited turns return nil.
func (d *Decoder) OutputSteps() []map[string]any {
	if d.status != "completed" || d.sinkFailed {
		return nil
	}
	steps := make([]bridgeObj, 0, len(d.ordered))
	hasNativeSignature := false
	for _, b := range d.ordered {
		switch b.kind {
		case "model_output":
			steps = append(steps, bridgeObj{"type": b.kind, "content": []bridgeObj{{"type": "text", "text": b.txt.String()}}})
		case "thought":
			s := bridgeObj{"type": b.kind}
			if b.sig.Len() > 0 {
				s["signature"] = b.sig.String()
				hasNativeSignature = true
			}
			if strings.TrimSpace(b.txt.String()) != "" {
				s["summary"] = []bridgeObj{{"type": "text", "text": b.txt.String()}}
			}
			steps = append(steps, s)
		case "function_call":
			call := bridgeObj{"type": b.kind, "id": b.callID, "name": b.name, "arguments": b.parsed}
			if !hasNativeSignature {
				// Record the absence at the source. Omitting an original signed
				// thought from client input must never qualify for this case.
				call[unsignedNativeCall] = true
			}
			steps = append(steps, call)
		}
	}
	return steps
}

func (b *bridgeBlock) item() bridgeObj {
	switch b.kind {
	case "model_output":
		return bridgeObj{"type": "message", "id": b.id, "role": "assistant", "status": b.status, "content": []any{b.textPart()}}
	case "thought":
		summary := []any{}
		if b.summary {
			summary = append(summary, b.summaryPart())
		}
		return bridgeObj{"type": "reasoning", "id": b.id, "status": b.status, "summary": summary}
	default:
		return bridgeObj{"type": "function_call", "id": b.id, "status": b.status, "call_id": b.callID, "name": b.name, "arguments": b.args.String()}
	}
}
func (b *bridgeBlock) textPart() bridgeObj {
	return bridgeObj{"type": "output_text", "text": b.txt.String(), "annotations": []any{}}
}
func (b *bridgeBlock) summaryPart() bridgeObj {
	return bridgeObj{"type": "summary_text", "text": b.txt.String()}
}
func (b *bridgeBlock) event(extra bridgeObj) bridgeObj {
	if extra == nil {
		extra = bridgeObj{}
	}
	extra["output_index"] = b.n
	extra["item_id"] = b.id
	return extra
}

// Run emits at most one terminal Responses event. It returns a non-nil error
// for upstream failures, interruption and downstream write errors. A normal
// token-limit stop is response.incomplete and returns nil. Cancel/close the
// transport with ctx on disconnect: a plain io.Reader cannot unblock on its own.
func (d *Decoder) Run(ctx context.Context, src io.Reader, emit func(map[string]any) error) (err error) {
	if d.started {
		return errors.New("Gemini decoder already consumed")
	}
	d.started = true
	d.emit = emit
	if src == nil {
		return errors.New("missing Gemini SSE response body")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	defer func() {
		if err == nil || d.sinkFailed || ctx.Err() != nil {
			return
		}
		d.status = "failed"
		d.failure = bridgeObj{"code": "server_error", "message": err.Error()}
		// Do not replace an upstream error with an error while sending failure.
		_ = d.send("response.failed", bridgeObj{"response": d.Response()})
	}()
	if err = d.send("response.created", bridgeObj{"response": d.Response()}); err != nil {
		return err
	}
	if err = d.send("response.in_progress", bridgeObj{"response": d.Response()}); err != nil {
		return err
	}
	s := bufio.NewScanner(src)
	const maxFrame = 8 << 20
	s.Buffer(make([]byte, 8192), maxFrame)
	var data strings.Builder
	var typ string
	handle := func() (bool, error) {
		defer func() { data.Reset(); typ = "" }()
		if data.Len() == 0 {
			return false, nil
		}
		raw := strings.TrimSuffix(data.String(), "\n")
		if strings.TrimSpace(raw) == "[DONE]" {
			return false, errors.New("Gemini stream ended before interaction.completed")
		}
		m, ok := bridgeJSONObj(raw)
		if !ok {
			return false, errors.New("invalid JSON in Gemini stream")
		}
		wire := bridgeString(m["event_type"])
		if wire == "" {
			wire = typ
			if wire != "" {
				m["event_type"] = wire
			}
		}
		if wire == "" || (typ != "" && typ != "message" && wire != typ) {
			return false, errors.New("missing or inconsistent Gemini stream event type")
		}
		if d.FilterEvent != nil {
			filtered, err := d.FilterEvent(m)
			if err != nil {
				return false, err
			}
			if filtered == nil || bridgeString(filtered["event_type"]) != wire {
				return false, errors.New("Gemini event rule removed or changed an event discriminator")
			}
			m = filtered
		}
		return d.handle(m)
	}
	for s.Scan() {
		if e := ctx.Err(); e != nil {
			return e
		}
		line := strings.TrimSuffix(s.Text(), "\r")
		if line == "" {
			done, e := handle()
			if e != nil || done {
				return e
			}
			continue
		}
		field, val, ok := strings.Cut(line, ":")
		if !ok {
			val = ""
		}
		val = strings.TrimPrefix(val, " ")
		switch field {
		case "event":
			typ = val
		case "data":
			if data.Len()+len(val)+1 > maxFrame {
				return errors.New("Gemini SSE event exceeds size limit")
			}
			data.WriteString(val)
			data.WriteByte('\n')
		}
	}
	if e := ctx.Err(); e != nil {
		return e
	}
	if e := s.Err(); e != nil {
		return fmt.Errorf("reading Gemini SSE stream: %w", e)
	}
	done, e := handle()
	if e != nil || done {
		return e
	}
	return errors.New("Gemini stream ended before interaction.completed")
}

func (d *Decoder) handle(e bridgeObj) (bool, error) {
	typ := bridgeString(e["event_type"])
	switch typ {
	case "step.start", "step.delta", "step.stop":
		i, ok := bridgeInt(e["index"])
		if !ok {
			return false, errors.New("Gemini step has missing or invalid index")
		}
		b := d.byWireIndex[i]
		if typ == "step.start" {
			if b != nil {
				return false, errors.New("duplicated Gemini step.start")
			}
			return false, d.start(i, bridgeMap(e["step"]))
		}
		if b == nil || b.status != "in_progress" {
			return false, errors.New("Gemini step delta/stop has no open step")
		}
		if typ == "step.stop" {
			return false, d.stop(b, false)
		}
		return false, d.delta(b, bridgeMap(e["delta"]))
	case "interaction.completed":
		v := bridgeMap(e["interaction"])
		if v == nil {
			return false, errors.New("Gemini terminal has no interaction")
		}
		status := bridgeString(v["status"])
		if u := bridgeMap(v["usage"]); u != nil {
			var err error
			d.usage, err = bridgeUsage(u)
			if err != nil {
				return false, err
			}
		}
		if status != "completed" && status != "requires_action" && status != "incomplete" {
			return false, errors.New("Gemini interaction did not complete successfully")
		}
		calls := 0
		for _, b := range d.ordered {
			if b.status == "in_progress" {
				if status != "incomplete" {
					return false, errors.New("Gemini completed with an unfinished step")
				}
				if err := d.stop(b, true); err != nil {
					return false, err
				}
			}
			if b.kind == "function_call" {
				calls++
			}
		}
		if status == "requires_action" && calls == 0 {
			return false, errors.New("Gemini requires_action has no function call")
		}
		d.status = "completed"
		if status == "incomplete" {
			d.status = "incomplete"
			d.incomplete = bridgeObj{"reason": "max_output_tokens"}
		}
		return true, d.send("response."+d.status, bridgeObj{"response": d.Response()})
	case "error", "interaction.failed", "interaction.cancelled":
		// Error bodies can echo user input, tool arguments, signatures, or tokens.
		return false, errors.New("Gemini reported an upstream stream error")
	default:
		// Interactions also sends start, status and keep-alive notifications.
		// They are not generation output and never constitute terminal success.
		if strings.HasPrefix(typ, "step.") {
			return false, errors.New("unsupported Gemini step event")
		}
		return false, nil
	}
}

// Responses input_tokens includes cache reads; Google output tokens exclude
// thinking. Include cache/reasoning detail only where reported. Missing totals
// are not a measured zero (the gateway may mark a usage row unknown).
func bridgeUsage(u bridgeObj) (bridgeObj, error) {
	counts := map[string]int{}
	for _, k := range []string{"total_input_tokens", "total_cached_tokens", "total_output_tokens", "total_thought_tokens", "total_tokens"} {
		if v := u[k]; v != nil {
			n, ok := bridgeInt(v)
			if !ok || int64(n) > 1<<29 {
				return nil, errors.New("invalid Gemini token count")
			}
			counts[k] = n
		}
	}
	out := bridgeObj{}
	if n, ok := counts["total_input_tokens"]; ok {
		out["input_tokens"] = n
	}
	if n, ok := counts["total_cached_tokens"]; ok {
		if total, hasIn := counts["total_input_tokens"]; hasIn && n > total {
			return nil, errors.New("Gemini cached tokens exceed input")
		}
		out["input_tokens_details"] = bridgeObj{"cached_tokens": n}
	}
	thought, hasThought := counts["total_thought_tokens"]
	if n, ok := counts["total_output_tokens"]; ok {
		out["output_tokens"] = n + thought
	}
	if hasThought {
		out["output_tokens_details"] = bridgeObj{"reasoning_tokens": thought}
	}
	if n, ok := counts["total_tokens"]; ok {
		out["total_tokens"] = n
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}
