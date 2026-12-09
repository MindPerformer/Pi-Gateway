package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

func bridgeFixtureMap(t *testing.T, s string) bridgeObj {
	t.Helper()
	m, ok := bridgeJSONObj(s)
	if !ok {
		t.Fatal("invalid test JSON", s)
	}
	return m
}
func bridgeFixtureFrame(m bridgeObj) string {
	raw, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return "event: " + bridgeString(m["event_type"]) + "\r\ndata: " + string(raw) + "\r\n\r\n"
}
func bridgeFixtureStep(typ string, i int, data bridgeObj) string {
	k := strings.TrimPrefix(typ, "step.")
	m := bridgeObj{"event_type": typ, "index": i}
	if k == "start" {
		m["step"] = data
	} else if k == "delta" {
		m["delta"] = data
	}
	return bridgeFixtureFrame(m)
}
func bridgeFixtureEnd(status string, usage bridgeObj) string {
	m := bridgeObj{"status": status, "id": "native-private-id"}
	if usage != nil {
		m["usage"] = usage
	}
	return bridgeFixtureFrame(bridgeObj{"event_type": "interaction.completed", "interaction": m})
}

func TestBridgeBuildRequestMatchesPlanInteractions(t *testing.T) {
	// The public client can ask for JSON aggregation; Google's plan API must
	// still receive a full, stateless, typed and always-streaming request.
	req := bridgeFixtureMap(t, `{
		"model":"gemini-4-neon","stream":false,"store":true,"instructions":"Top policy.",
		"input":[{"role":"developer","content":[{"type":"input_text","text":"Be brief."}]},
			{"role":"user","content":[{"type":"input_text","text":"Inspect."},{"type":"input_image","image_url":"data:image/png;base64,aW1hZ2U="}]}],
		"tools":[{"type":"function","name":"inspect","description":"look","parameters":{"type":"object","properties":{}}, "strict":false}],
		"tool_choice":"required","parallel_tool_calls":true,"max_output_tokens":80,"reasoning":{"effort":"minimal","summary":"auto"},
		"include":["reasoning.encrypted_content"],"text":{"format":{"type":"text"}},"metadata":{"private":"local"}
	}`)
	body, err := BuildRequest(req, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := bridgeFixtureMap(t, `{
		"model":"gemini-4-neon","store":false,"stream":true,"system_instruction":"Top policy.\n\nBe brief.",
		"input":[{"type":"user_input","content":[{"type":"text","text":"Inspect."},{"type":"image","mime_type":"image/png","data":"aW1hZ2U="}]}],
		"tools":[{"type":"function","name":"inspect","description":"look","parameters":{"type":"object","properties":{}}}],
		"generation_config":{"max_output_tokens":80,"thinking_level":"low","thinking_summaries":"auto","tool_choice":"any"}
	}`)
	if !bridgeSameJSON(want, body) {
		t.Errorf("wire body mismatch\ngot: %#v\nwant: %#v", body, want)
	}
	if _, ok := body["input"].([]map[string]any); !ok {
		t.Fatal("native history is not []map[string]any")
	}
}

func TestBridgeModelSpecificThinkingAndUnsupportedOptions(t *testing.T) {
	for _, ex := range []struct{ id, request, expected string }{
		{"gemini-4-neon", "none", "low"}, {"gemini-4-hydrogen", "max", "xhigh"}, {"gemini-4-carbon", "xhigh", "high"},
		{"gemini-3.5-flash-lite", "", "minimal"}, {"gemini-3.5-flash-lite", "xhigh", "high"}, {"gemini-4-neon", "high", "high"},
	} {
		req := bridgeObj{"model": ex.id, "input": "test", "reasoning": bridgeObj{"effort": ex.request}}
		b, err := BuildRequest(req, nil)
		if err != nil || bridgeMap(b["generation_config"])["thinking_level"] != ex.expected {
			t.Fatalf("%+v => %v %v", ex, b, err)
		}
	}
	for _, ex := range []struct {
		name   string
		fields bridgeObj
	}{
		{"unknown model", bridgeObj{"model": "gemini/not-in-plan"}}, {"sampling", bridgeObj{"temperature": 0.8}},
		{"structured output", bridgeObj{"text": bridgeObj{"format": bridgeObj{"type": "json_schema"}}}},
		{"lost parent", bridgeObj{"previous_response_id": "missing"}}, {"invalid length", bridgeObj{"max_output_tokens": 65537}},
		{"unsupported external tool", bridgeObj{"tools": []any{bridgeObj{"type": "web_search"}}}},
		{"unsupported strict", bridgeObj{"tools": []any{bridgeObj{"type": "function", "name": "x", "strict": true}}}},
		{"unknown effort", bridgeObj{"reasoning": bridgeObj{"effort": "volatile"}}},
		{"unknown tool choice", bridgeObj{"tool_choice": "required"}},
		{"remote image", bridgeObj{"input": []any{bridgeObj{"role": "user", "content": []any{bridgeObj{"type": "input_image", "image_url": "https://example.test/file.jpg"}}}}}},
		{"bad base64", bridgeObj{"input": []any{bridgeObj{"role": "user", "content": []any{bridgeObj{"type": "input_image", "image_url": "data:image/png;base64,?:!"}}}}}},
		{"unknown referenced item", bridgeObj{"input": []any{bridgeObj{"type": "item_reference", "id": "unknown"}}}},
		{"provider-native input is not trusted", bridgeObj{"input": []any{bridgeObj{"type": "thought", "signature": "not-an-output-item"}}}},
	} {
		t.Run(ex.name, func(t *testing.T) {
			req := bridgeObj{"model": "gemini-4-neon", "input": "test"}
			for k, v := range ex.fields {
				req[k] = v
			}
			if b, err := BuildRequest(req, nil); err == nil || b != nil {
				t.Fatalf("unsupported request accepted: %#v", b)
			}
		})
	}
}

func bridgeFixtureTurn() string {
	start := func(i int, s bridgeObj) string { return bridgeFixtureStep("step.start", i, s) }
	delta := func(i int, s bridgeObj) string { return bridgeFixtureStep("step.delta", i, s) }
	stop := func(i int) string { return bridgeFixtureStep("step.stop", i, nil) }
	return ": beat\r\n\r\n" + start(5, bridgeObj{"type": "thought"}) +
		delta(5, bridgeObj{"type": "thought_summary", "content": bridgeObj{"type": "text", "text": "Checking."}}) +
		delta(5, bridgeObj{"type": "thought_signature", "signature": "opaque_"}) +
		delta(5, bridgeObj{"type": "thought_signature", "signature": "state"}) + stop(5) +
		start(3, bridgeObj{"type": "model_output"}) + delta(3, bridgeObj{"type": "text", "text": "I'll look. "}) + delta(3, bridgeObj{"type": "text", "text": "你好"}) + stop(3) +
		start(9, bridgeObj{"type": "function_call", "id": "call_1", "name": "read", "arguments": bridgeObj{}}) +
		start(11, bridgeObj{"type": "function_call", "id": "call_2", "name": "read"}) +
		delta(9, bridgeObj{"type": "arguments_delta", "arguments": "{\"id\":"}) +
		delta(11, bridgeObj{"type": "arguments_delta", "arguments": "{\"id\":2}"}) + stop(11) +
		delta(9, bridgeObj{"type": "arguments_delta", "arguments": "9007199254740993}"}) + stop(9) +
		bridgeFixtureEnd("requires_action", bridgeObj{"total_input_tokens": 114, "total_cached_tokens": 10, "total_output_tokens": 26, "total_thought_tokens": 44, "total_tokens": 184}) +
		"data: [DONE]\n\n"
}

func TestBridgeStreamTerminalAndNativeReplay(t *testing.T) {
	d := NewDecoder("resp_fixture", "alias")
	var ev []bridgeObj
	err := d.Run(context.Background(), iotest.OneByteReader(strings.NewReader(bridgeFixtureTurn())), func(e bridgeObj) error {
		if e["sequence_number"] != len(ev) {
			t.Errorf("sequence gap: %v", e)
		}
		if e["type"] == "response.completed" && (len(d.OutputSteps()) != 4 || d.Response()["status"] != "completed") {
			t.Fatal("replay state unavailable in terminal callback")
		}
		ev = append(ev, e)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	r := d.Response()
	out := r["output"].([]any)
	if len(out) != 4 || r["id"] != "resp_fixture" || r["model"] != "alias" || r["status"] != "completed" {
		t.Fatal(r)
	}
	usage := bridgeObj{"input_tokens": 114, "input_tokens_details": bridgeObj{"cached_tokens": 10}, "output_tokens": 70, "output_tokens_details": bridgeObj{"reasoning_tokens": 44}, "total_tokens": 184}
	if !bridgeSameJSON(r["usage"], usage) {
		t.Errorf("usage mismatch: %v", r["usage"])
	}
	if got := bridgeMap(out[1])["content"].([]any)[0].(bridgeObj)["text"]; got != "I'll look. 你好" {
		t.Errorf("message content = %s", got)
	}
	if call := bridgeMap(out[2]); call["id"] == call["call_id"] || call["call_id"] != "call_1" || call["arguments"] != "{\"id\":9007199254740993}" {
		t.Errorf("call = %v", call)
	}
	if got := bridgeMap(out[3])["call_id"]; got != "call_2" {
		t.Errorf("second call = %s", got)
	}
	all, _ := json.Marshal(ev)
	for _, forbidden := range []string{"opaque_", "native-private-id", "thought_signature"} {
		if strings.Contains(string(all), forbidden) {
			t.Error("private provider state leaked into public SSE")
		}
	}
	for _, typ := range []string{"response.created", "response.in_progress", "response.output_item.added", "response.reasoning_summary_part.added", "response.reasoning_summary_text.delta", "response.reasoning_summary_text.done", "response.reasoning_summary_part.done", "response.content_part.added", "response.output_text.delta", "response.output_text.done", "response.content_part.done", "response.function_call_arguments.delta", "response.function_call_arguments.done", "response.output_item.done", "response.completed"} {
		if !strings.Contains(string(all), fmt.Sprintf("%q", typ)) {
			t.Errorf("missing event %s", typ)
		}
	}
	if ev[0]["type"] != "response.created" || ev[len(ev)-1]["type"] != "response.completed" || !reflect.DeepEqual(ev[len(ev)-1]["response"], r) {
		t.Fatal("wire and aggregate terminal responses differ")
	}
	native := d.OutputSteps()
	if native[0]["type"] != "thought" || native[0]["signature"] != "opaque_state" || bridgeMap(native[2]["arguments"])["id"] != json.Number("9007199254740993") {
		t.Fatalf("lost signed native replay or argument precision: %#v", native)
	}
	result1 := bridgeObj{"type": "function_call_output", "call_id": "call_1", "output": "ok"}
	result2 := bridgeObj{"type": "function_call_output", "call_id": "call_2", "output": []any{bridgeObj{"type": "input_image", "image_url": "data:image/png;base64,aW1hZ2U="}, bridgeObj{"type": "input_text", "text": "second"}}}
	body, err := BuildRequest(bridgeObj{"model": "gemini-4-carbon", "previous_response_id": "matching", "input": []any{result2, result1}}, native)
	if err != nil {
		t.Fatal(err)
	}
	steps := body["input"].([]bridgeObj)
	if len(steps) != 6 || steps[4]["name"] != "read" || steps[4]["call_id"] != "call_2" || steps[5]["result"] != "ok" || steps[4]["result"].([]bridgeObj)[0]["text"] != "second" {
		t.Fatal(steps)
	}

	stored := map[string]bridgeObj{}
	for i, public := range out {
		id := bridgeString(bridgeMap(public)["id"])
		stored[id] = NativeReplayStep(id, native[i])
	}
	replay := func(m bridgeObj) (bridgeObj, bool) { s, ok := stored[bridgeString(m["id"])]; return s, ok }
	items := append([]any{bridgeObj{"role": "user", "content": "Lookup"}}, out...)
	items = append(items, result2, result1)
	b, err := BuildRequestWithReplay(bridgeObj{"model": "gemini-4-neon", "input": items}, nil, replay)
	if err != nil {
		t.Fatal(err)
	}
	full := b["input"].([]bridgeObj)
	if len(full) != 7 || !bridgeSameJSON(full[1:], steps) {
		t.Fatalf("full-history != previous-state reconstruction\n%v\n%v", full, steps)
	}
	bad := []any{out[0], bridgeObj{"type": "function_call", "id": bridgeMap(out[2])["id"], "call_id": "call_1", "name": "read", "arguments": "{\"id\":3}"}, result1}
	if _, err := BuildRequestWithReplay(bridgeObj{"model": "gemini-4-neon", "input": bad}, nil, replay); err == nil {
		t.Fatal("altered call was trusted")
	}
	if _, err := BuildRequest(bridgeObj{"model": "gemini-4-neon", "input": items}, nil); err == nil {
		t.Fatal("untrusted reasoning accepted without server state")
	}
	// Genuine individual items from two distinct responses are not a signed pair.
	mixed := bridgeObj{"type": "function_call", "id": "fc_second-turn_2", "call_id": "call_1", "name": "read", "arguments": bridgeMap(out[2])["arguments"]}
	stored["fc_second-turn_2"] = NativeReplayStep("fc_second-turn_2", native[2])
	if _, err := BuildRequestWithReplay(bridgeObj{"model": "gemini-4-neon", "input": []any{out[0], mixed, result1}}, nil, replay); err == nil {
		t.Fatal("spliced response signatures accepted")
	}
}

func TestBridgeFailuresDoNotCompleteOrExposeNativeState(t *testing.T) {
	start := bridgeFixtureStep("step.start", 0, bridgeObj{"type": "model_output"})
	text := bridgeFixtureStep("step.delta", 0, bridgeObj{"type": "text", "text": "Partial"})
	done := bridgeFixtureStep("step.stop", 0, nil)
	call := bridgeFixtureStep("step.start", 1, bridgeObj{"type": "function_call", "id": "abc", "name": "lookup"})
	for name, wire := range map[string]string{
		"eof": start + text, "done_without_terminal": start + text + "data: [DONE]\n\n",
		"malformed": "data: {invalid\n\n", "extra JSON": "data: {}{}\n\n",
		"event mismatch":   "event: step.stop\ndata: {\"event_type\":\"interaction.completed\"}\n\n",
		"mismatched delta": start + bridgeFixtureStep("step.delta", 0, bridgeObj{"type": "thought_signature", "signature": "secret"}),
		"unknown step":     bridgeFixtureStep("step.stop", 99, nil), "reopened index": start + done + start,
		"unfinished terminal":    start + bridgeFixtureEnd("completed", nil),
		"missing signed thought": call + bridgeFixtureStep("step.stop", 1, nil) + bridgeFixtureEnd("requires_action", nil),
		"bad call JSON":          call + bridgeFixtureStep("step.delta", 1, bridgeObj{"type": "arguments_delta", "arguments": "{"}) + bridgeFixtureStep("step.stop", 1, nil),
		"missing function call":  bridgeFixtureEnd("requires_action", nil), "native failure": bridgeFixtureEnd("failed", nil),
		"upstream error": bridgeFixtureFrame(bridgeObj{"event_type": "error", "error": bridgeObj{"message": "secret fixture content"}}),
	} {
		t.Run(name, func(t *testing.T) {
			d := NewDecoder("resp_bad", "gemini-4-neon")
			var terminal []any
			err := d.Run(context.Background(), strings.NewReader(wire), func(e bridgeObj) error {
				switch e["type"] {
				case "response.completed", "response.incomplete", "response.failed":
					terminal = append(terminal, e["type"])
				}
				return nil
			})
			if err == nil || strings.Contains(err.Error(), "secret") || !reflect.DeepEqual(terminal, []any{"response.failed"}) || d.OutputSteps() != nil {
				t.Errorf("error=%v terminals=%v replay=%v", err, terminal, d.OutputSteps())
			}
		})
	}

	d := NewDecoder("resp_partial", "model")
	if err := d.Run(context.Background(), strings.NewReader(start+text+bridgeFixtureEnd("incomplete", nil)), nil); err != nil {
		t.Fatal(err)
	}
	r := d.Response()
	if r["status"] != "incomplete" || bridgeMap(r["incomplete_details"])["reason"] != "max_output_tokens" || r["usage"] != nil || d.OutputSteps() != nil {
		t.Fatal(r)
	}
	if got := bridgeMap(r["output"].([]any)[0]); got["status"] != "incomplete" {
		t.Fatal("incomplete item was marked complete")
	}

	d = NewDecoder("resp_sink", "model")
	var writes int
	want := errors.New("client gone")
	err := d.Run(context.Background(), strings.NewReader(start+text+done+bridgeFixtureEnd("completed", nil)), func(e bridgeObj) error {
		writes++
		if e["type"] == "response.output_text.delta" {
			return want
		}
		return nil
	})
	if !errors.Is(err, want) || writes != 5 || d.OutputSteps() != nil {
		t.Fatalf("downstream error=%v writes=%d", err, writes)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d = NewDecoder("resp_canceled", "model")
	if err := d.Run(ctx, strings.NewReader(""), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("context cancel: %v", err)
	}
}

func TestBridgeKeepsRawStatePrivateAndAllowsTextRules(t *testing.T) {
	d := NewDecoder("resp_test", "model")
	d.FilterEvent = func(e bridgeObj) (bridgeObj, error) {
		delta := bridgeMap(e["delta"])
		if delta["type"] == "text" {
			delta["text"] = "visible"
		}
		return e, nil
	}
	src := bridgeFixtureStep("step.start", 0, bridgeObj{"type": "thought", "signature": "native-only"}) + bridgeFixtureStep("step.stop", 0, nil) +
		bridgeFixtureStep("step.start", 1, bridgeObj{"type": "model_output"}) + bridgeFixtureStep("step.delta", 1, bridgeObj{"type": "text", "text": "original"}) +
		bridgeFixtureStep("step.stop", 1, nil) + bridgeFixtureEnd("completed", nil)
	if err := d.Run(context.Background(), strings.NewReader(src), nil); err != nil {
		t.Fatal(err)
	}
	r, _ := json.Marshal(d.Response())
	if !strings.Contains(string(r), "visible") || strings.Contains(string(r), "original") || strings.Contains(string(r), "native-only") {
		t.Fatalf("bad public result: %s", r)
	}
	steps := d.OutputSteps()
	if steps[0]["signature"] != "native-only" || len(d.Response()["output"].([]any)[0].(bridgeObj)["summary"].([]any)) != 0 {
		t.Fatal("signature-only thought was lost or displayed as text")
	}
	if err := d.Run(context.Background(), strings.NewReader(""), nil); err == nil {
		t.Fatal("reused decoder")
	}
}

func TestBridgeToolResultsEnforcePairing(t *testing.T) {
	prior := []bridgeObj{{"type": "user_input", "content": []any{}}, {"type": "thought", "signature": "from-provider"}, {"type": "function_call", "id": "c1", "name": "x", "arguments": bridgeObj{}}}
	res := bridgeObj{"type": "function_call_output", "call_id": "c1", "output": "done"}
	for name, items := range map[string][]any{
		"no answer": {}, "unknown answer": {bridgeObj{"type": "function_call_output", "call_id": "c2", "output": "no"}},
		"duplicate answer": {res, res}, "user before result": {bridgeObj{"role": "user", "content": "new"}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := BuildRequest(bridgeObj{"model": "gemini-4-carbon", "input": items}, prior); err == nil {
				t.Fatal("accepted bad call/result sequence")
			}
		})
	}
}

func TestBridgeReportedZeroIsDistinctFromMissingUsage(t *testing.T) {
	for _, tc := range []struct {
		in   bridgeObj
		want bridgeObj
	}{
		{nil, nil},
		{bridgeObj{"total_output_tokens": 0}, bridgeObj{"output_tokens": 0}},
		{bridgeObj{"total_thought_tokens": 4}, bridgeObj{"output_tokens_details": bridgeObj{"reasoning_tokens": 4}}},
		{bridgeObj{"total_input_tokens": 7, "total_cached_tokens": 0}, bridgeObj{"input_tokens": 7, "input_tokens_details": bridgeObj{"cached_tokens": 0}}},
	} {
		got, err := bridgeUsage(tc.in)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%v => %v %v want %v", tc.in, got, err, tc.want)
		}
	}
}

func TestBridgePersistentDeveloperInstructionsButNotTransientTopLevel(t *testing.T) {
	req1 := bridgeObj{"model": "gemini-4-hydrogen", "instructions": "Only for turn one.", "input": []any{
		bridgeObj{"role": "developer", "content": "Keep units."}, bridgeObj{"role": "system", "content": []any{bridgeObj{"type": "input_text", "text": "Speak clearly."}}}, bridgeObj{"role": "user", "content": "Start."},
	}}
	p, err := PersistentInstructions(req1, "")
	if err != nil || p != "Keep units.\n\nSpeak clearly." {
		t.Fatal(p, err)
	}
	first, err := BuildRequest(req1, nil)
	if err != nil || first["system_instruction"] != "Only for turn one.\n\n"+p {
		t.Fatal(first, err)
	}
	req2 := bridgeObj{"model": "gemini-4-hydrogen", "instructions": "Only for turn two.", "previous_response_id": "trusted", "input": []any{
		bridgeObj{"role": "developer", "content": "Now use SI."}, bridgeObj{"role": "user", "content": "Continue."},
	}}
	p2, err := PersistentInstructions(req2, p)
	if err != nil || p2 != p+"\n\nNow use SI." {
		t.Fatal(p2, err)
	}
	next, err := BuildRequest(WithPreviousInstructions(req2, p), first["input"].([]bridgeObj))
	if err != nil || next["system_instruction"] != "Only for turn two.\n\n"+p2 {
		t.Fatal(next, err)
	}
	if len(req2["input"].([]any)) != 2 {
		t.Fatal("mutated public input")
	}
	req3 := bridgeObj{"model": "gemini-4-hydrogen", "previous_response_id": "trusted", "input": "Next turn"}
	last, err := BuildRequest(WithPreviousInstructions(req3, p2), next["input"].([]bridgeObj))
	if err != nil || last["system_instruction"] != p2 || len(last["input"].([]bridgeObj)) != 3 {
		t.Fatal(last, err)
	}
	if req3["input"] != "Next turn" {
		t.Fatal("mutated original string input")
	}
	if _, e := PersistentInstructions(bridgeObj{"input": []any{bridgeObj{"role": "developer", "content": []any{bridgeObj{"type": "input_image", "image_url": "data:image/png;base64,aW1hZ2U="}}}}}, ""); e == nil {
		t.Fatal("invalid developer image persisted")
	}
}
func TestBridgeOpaqueIDReplayAndExactNativeRuleLevels(t *testing.T) {
	// The authenticated resolver yields canonical IDs from its own store,
	// independently of what opaque values or visible summaries a user submits.
	steps := map[string]bridgeObj{
		"gateway-ref": NativeReplayStep("rs_turn_0", bridgeObj{"type": "thought", "signature": "real-signature"}),
		"fc_turn_1":   NativeReplayStep("fc_turn_1", bridgeObj{"type": "function_call", "id": "call_1", "name": "lookup", "arguments": bridgeObj{}}),
	}
	req := bridgeObj{"model": "gemini-4-carbon", "input": []any{bridgeObj{"role": "user", "content": "?"}, bridgeObj{"type": "reasoning", "encrypted_content": "gateway-ref", "signature": "not-trusted"}, bridgeObj{"type": "function_call", "id": "fc_turn_1", "call_id": "call_1", "name": "lookup", "arguments": "{}"}, bridgeObj{"type": "function_call_output", "call_id": "call_1", "output": "x"}}}
	body, err := BuildRequestWithReplay(req, nil, func(item bridgeObj) (bridgeObj, bool) {
		key := bridgeString(item["id"])
		if key == "" {
			key = bridgeString(item["encrypted_content"])
		}
		step, ok := steps[key]
		return step, ok
	})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := json.Marshal(body)
	if strings.Contains(string(s), "_pi_replay_item") || strings.Contains(string(s), "gateway-ref") || strings.Contains(string(s), "not-trusted") || !strings.Contains(string(s), "real-signature") {
		t.Fatal("incorrect replay state")
	}
	if !SupportedThinkingLevel("gemini-4-neon", "xhigh") || SupportedThinkingLevel("gemini-4-carbon", "xhigh") || SupportedThinkingLevel("unlisted", "low") {
		t.Fatal("native rule levels should reflect actual model without clamping")
	}
}
