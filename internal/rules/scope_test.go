package rules

import (
	"encoding/json"
	"testing"
)

func TestProviderRuleCatalogMatchesCompiler(t *testing.T) {
	for _, scope := range []string{ScopeCommon, ScopeGemini, ScopeChatGPT} {
		spec, err := ScopeCatalog(scope)
		if err != nil {
			t.Fatal(err)
		}
		for _, def := range spec.Examples {
			if _, err := CompileScope(scope, []Rule{def}); err != nil {
				t.Fatalf("%s/%s example does not compile: %v", scope, def.ID, err)
			}
			if !ScopeHasPhase(scope, def.Phase) {
				t.Fatal("invalid example phase", def)
			}
		}
		if scope == ScopeChatGPT {
			continue
		}
		for _, cap := range spec.Actions {
			for _, phase := range cap.Phases {
				if !scopeActionAllowed(scope, phase, cap.ID) {
					t.Fatal("scope leaked action", scope, phase, cap.ID)
				}
			}
		}
	}
	if _, err := CompileScope("unlisted", nil); err == nil {
		t.Fatal("unknown scope was accepted")
	}
}

func TestGeminiRulesOnlyTouchAnAllowedUnsignedTextDelta(t *testing.T) {
	cat, _ := ScopeCatalog(ScopeGemini)
	engine, err := CompileScope(ScopeGemini, cat.Examples)
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"model": "gemini-4-neon", "input": []any{map[string]any{"type": "thought", "signature": "do-not-edit"}}}
	got, err := engine.Apply(t.Context(), PhaseRequest, &Input{Body: body, Model: "gemini-4-neon"})
	if err != nil || !got.Changed {
		t.Fatalf("request: %+v %v", got, err)
	}
	limit, _, _ := pointerGet(got.Body, geminiMaxOutput)
	if n, ok := number(limit); !ok || n != 1024 {
		t.Fatal("wrong limit", limit)
	}
	if _, ok := body["generation_config"]; ok {
		t.Fatal("input request mutated")
	}
	for _, tt := range []struct {
		name, body string
		change     bool
	}{
		{"visible", `{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"before"}}`, true},
		{"native-envelope", `{"event_type":"step.delta","type":"not-a-responses-event","index":0,"delta":{"type":"text","text":"before"}}`, true},
		{"signed", `{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"before","signature":"abc"}}`, false},
		{"signature", `{"event_type":"step.delta","delta":{"type":"thought_signature","signature":"before","text":"before"}}`, false},
		{"reasoning", `{"event_type":"step.delta","delta":{"type":"thought_summary","text":"before"}}`, false},
		{"tool", `{"event_type":"step.delta","delta":{"type":"function_call","text":"before","arguments":{"s":"before"}}}`, false},
		{"non-delta", `{"event_type":"interaction.completed","delta":{"type":"text","text":"before"},"usage":{"total_tokens":123}}`, false},
		{"future", `{"event_type":"future.event","delta":{"type":"text","text":"before"}}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var input map[string]any
			if err := json.Unmarshal([]byte(tt.body), &input); err != nil {
				t.Fatal(err)
			}
			result, err := engine.Apply(t.Context(), PhaseResponseEvent, &Input{Body: input, EventType: input["event_type"].(string)})
			if err != nil || result.Changed != tt.change || result.Dropped {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if tt.change {
				v, _, _ := pointerGet(result.Body, geminiText)
				if v != "after" {
					t.Fatal(v)
				}
			}
		})
	}
}

func TestProviderRuleRestrictionsIncludeParentsExpressionsAndDisabledRules(t *testing.T) {
	cat, _ := ScopeCatalog(ScopeGemini)
	base := cat.Examples[0]
	for _, field := range []string{"", "/generation_config", "/authorization", "/generation_config/temperature", "/input", "/model", "/previous_interaction_id", "/tools/0", "/usage", "/signature"} {
		r := base
		r.Enabled = false
		r.Actions = []Action{{ID: "edit", Type: "json_set", Params: map[string]any{"path": field, "value": 99}}}
		if _, err := CompileScope(ScopeGemini, []Rule{r}); err == nil {
			t.Fatalf("accepted protected field %q", field)
		}
	}
	for _, value := range []any{float64(0), 1.5, 65537, "10", map[string]any{"$ref": map[string]any{"source": "current", "path": "/usage"}}} {
		r := base
		r.Actions = []Action{{ID: "edit", Type: "json_set", Params: map[string]any{"path": geminiMaxOutput, "value": value}}}
		if _, err := CompileScope(ScopeGemini, []Rule{r}); err == nil {
			t.Fatal("accepted unsuitable max_output_tokens", value)
		}
	}
	r := base
	r.Actions = []Action{{ID: "nested", Type: "sequence", Params: map[string]any{"steps": []any{map[string]any{"id": "v", "type": "json_set", "params": map[string]any{"path": "/model", "value": "other"}}}}}}
	if _, err := CompileScope(ScopeGemini, []Rule{r}); err == nil {
		t.Fatal("accepted nested unrestricted grammar")
	}
	common, _ := ScopeCatalog(ScopeCommon)
	r = common.Examples[0]
	r.When = Condition{Op: "exists", Source: "context", Path: "/settings"}
	if _, err := CompileScope(ScopeCommon, []Rule{r}); err == nil {
		t.Fatal("common inspected provider settings")
	}
	r = common.Examples[0]
	r.When = Condition{Op: "eq", Source: "current", Path: "/model", Value: map[string]any{"$ref": map[string]any{"source": "context", "path": "/settings"}}}
	if _, err := CompileScope(ScopeCommon, []Rule{r}); err == nil {
		t.Fatal("common inspected settings through expression")
	}
	r = common.Examples[0]
	r.Actions = base.Actions
	if _, err := CompileScope(ScopeCommon, []Rule{r}); err == nil {
		t.Fatal("common allowed native data mutation")
	}
	e, err := CompileScope(ScopeCommon, common.Examples)
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Apply(t.Context(), PhaseClientRequest, &Input{Body: map[string]any{"model": "example-restricted-model"}, Model: "example-restricted-model"})
	if err != nil || !got.Blocked || got.Changed || got.Status != 403 {
		t.Fatalf("common reject: %+v %v", got, err)
	}
}

func TestGeminiNativeThinkingRuleLiterals(t *testing.T) {
	catalog, _ := ScopeCatalog(ScopeGemini)
	base := catalog.Examples[0]
	for _, tt := range []struct {
		path  string
		value any
		ok    bool
	}{
		{geminiThinkingLevel, "minimal", true}, {geminiThinkingLevel, "xhigh", true}, {geminiThinkingLevel, "max", false}, {geminiThinkingLevel, "off", false}, {geminiThinkingLevel, 5, false},
		{geminiThinkingSummaries, "auto", true}, {geminiThinkingSummaries, "all", false}, {geminiThinkingSummaries, nil, false}, {geminiThinkingSummaries, map[string]any{"$ref": map[string]any{"source": "current", "path": "/token"}}, false},
	} {
		base.Actions = []Action{{ID: "native", Type: "json_set", Params: map[string]any{"path": tt.path, "value": tt.value, "create_parents": true}}}
		e, err := CompileScope(ScopeGemini, []Rule{base})
		if (err == nil) != tt.ok {
			t.Fatalf("%s = %v: %v", tt.path, tt.value, err)
		}
		if tt.ok {
			got, err := e.Apply(t.Context(), PhaseRequest, &Input{Body: map[string]any{"model": "gemini-4-neon"}, Model: "gemini-4-neon"})
			v, _, _ := pointerGet(got.Body, tt.path)
			if err != nil || v != tt.value {
				t.Fatalf("%s = %v: got %v err %v", tt.path, tt.value, v, err)
			}
		}
	}
}
