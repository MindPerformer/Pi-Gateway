package rules

import (
	"fmt"
	"math"
	"slices"
)

const (
	ScopeChatGPT            = "chatgpt"
	ScopeGemini             = "gemini"
	ScopeCommon             = "common"
	geminiMaxOutput         = "/generation_config/max_output_tokens"
	geminiThinkingLevel     = "/generation_config/thinking_level"
	geminiThinkingSummaries = "/generation_config/thinking_summaries"
	geminiText              = "/delta/text"
)

func ScopeHasPhase(scope, phase string) bool {
	switch scope {
	case ScopeChatGPT:
		return IsPhase(phase)
	case ScopeCommon:
		return phase == PhaseClientRequest
	case ScopeGemini:
		return phase == PhaseRequest || phase == PhaseResponseEvent
	default:
		return false
	}
}

// CompileScope preserves the full legacy language for ChatGPT. Other providers
// expose a positive capability list; no inherited recipe, root replacement,
// nested flow or arbitrary pointer can rewrite protocol state.
func CompileScope(scope string, definitions []Rule) (*Engine, error) {
	if scope == ScopeChatGPT {
		return Compile(definitions)
	}
	if scope != ScopeGemini && scope != ScopeCommon {
		return nil, invalid("/provider", "unknown rule provider %q", scope)
	}
	return compileDefinitions(definitions, scope)
}

// Validate the detached, decoded AST that will actually execute, rather than
// trusting the original Go representation of an action value or expression.
func validateProviderRule(scope string, def Rule, path string) error {
	if !ScopeHasPhase(scope, def.Phase) {
		return invalid(path+"/phase", "phase %q is not available for %s", def.Phase, scope)
	}
	if err := validateScopeCondition(scope, def.Phase, def.When, path+"/when"); err != nil {
		return err
	}
	for j, action := range def.Actions {
		if err := validateScopeAction(scope, def.Phase, action, fmt.Sprintf("%s/actions/%d", path, j)); err != nil {
			return err
		}
	}
	return nil
}

var sharedFacts = []string{"/model", "/original_model", "/api_key_id", "/request_method", "/request_path", "/client_protocol"}

// Limit policy reads as well as writes. Common has no provider settings,
// credentials, native metadata, or provider-specific facts in its vocabulary.
func validateScopeCondition(scope, phase string, c Condition, path string) error {
	switch c.Op {
	case "always":
		return nil
	case "all", "any", "not":
		for i, child := range c.Conditions {
			if err := validateScopeCondition(scope, phase, child, fmt.Sprintf("%s/conditions/%d", path, i)); err != nil {
				return err
			}
		}
		return nil
	case "test":
		return invalid(path+"/op", "computed conditions are not available for %s", scope)
	}
	if !scopeReadAllowed(scope, phase, c.Source, c.Path) {
		return invalid(path+"/path", "source/path is not available for %s %s", scope, phase)
	}
	if m, ok := c.Value.(map[string]any); ok {
		if _, expr := m["$expr"]; expr {
			return invalid(path+"/value", "use a literal, not a computed expression")
		}
		if _, ref := m["$ref"]; ref {
			return invalid(path+"/value", "use a literal, not a reference")
		}
	}
	return nil
}

func scopeReadAllowed(scope, phase, source, path string) bool {
	if source == "context" {
		return slices.Contains(sharedFacts, path) || (scope == ScopeGemini && phase == PhaseResponseEvent && path == "/event_type")
	}
	if source != "" && source != "current" && source != "original" {
		return false
	}
	if scope == ScopeCommon {
		return path == "/model" || path == "/stream"
	}
	if phase == PhaseRequest {
		return slices.Contains([]string{"/model", "/system_instruction", geminiMaxOutput, geminiThinkingLevel, geminiThinkingSummaries, "/generation_config/tool_choice"}, path)
	}
	return slices.Contains([]string{"/event_type", "/delta/type", geminiText}, path)
}

func scopeActionAllowed(scope, phase, kind string) bool {
	switch scope {
	case ScopeCommon:
		return phase == PhaseClientRequest && kind == "reject_request"
	case ScopeGemini:
		return phase == PhaseRequest && (kind == "reject_request" || kind == "json_set") || phase == PhaseResponseEvent && kind == "text_replace"
	}
	return false
}
func validateScopeAction(scope, phase string, a Action, path string) error {
	if !scopeActionAllowed(scope, phase, a.Type) {
		return invalid(path+"/type", "%s is not available for %s %s", a.Type, scope, phase)
	}
	switch a.Type {
	case "json_set":
		switch p, _ := a.Params["path"].(string); p {
		case geminiMaxOutput:
			n, ok := number(a.Params["value"])
			if !ok || math.Trunc(n) != n || n < 1 || n > 65536 {
				return invalid(path+"/params/value", "max_output_tokens must be a literal integer in 1..65536")
			}
		case geminiThinkingLevel:
			level, ok := a.Params["value"].(string)
			if !ok || !slices.Contains([]string{"minimal", "low", "medium", "high", "xhigh"}, level) {
				return invalid(path+"/params/value", "thinking_level must be a literal supported Gemini thinking level")
			}
		case geminiThinkingSummaries:
			if v, ok := a.Params["value"].(string); !ok || v != "auto" {
				return invalid(path+"/params/value", "thinking_summaries must be the literal auto")
			}
		default:
			return invalid(path+"/params/path", "unsupported Gemini generation option")
		}
	case "text_replace":
		if p, _ := a.Params["path"].(string); p != geminiText {
			return invalid(path+"/params/path", "only the visible Gemini text delta %s may be changed", geminiText)
		}
	}
	return nil
}

// Native Interactions uses event_type, not the Responses type field. A
// thought, tool, non-text, signature, usage or terminal event is never passed
// to the transformation engine (even if a broad user rule matches).
func editableGeminiEvent(body any, eventType string) bool {
	kind, _ := objGet(body, "event_type")
	if kind != "step.delta" || (eventType != "" && eventType != "step.delta") {
		return false
	}
	delta, _ := objGet(body, "delta")
	deltaKind, _ := objGet(delta, "type")
	if deltaKind != "text" {
		return false
	}
	for _, k := range []string{"signature", "thought_signature"} {
		if _, ok := objGet(body, k); ok {
			return false
		}
		if _, ok := objGet(delta, k); ok {
			return false
		}
	}
	v, _ := objGet(delta, "text")
	_, ok := v.(string)
	return ok
}

// ScopeCatalog is detached like Catalog, but never suggests a ChatGPT-only
// action, example, expression, phase or context fact in another namespace.
func ScopeCatalog(scope string) (CatalogSpec, error) {
	if scope == ScopeChatGPT {
		return Catalog(), nil
	}
	if scope != ScopeGemini && scope != ScopeCommon {
		return CatalogSpec{}, invalid("/provider", "unknown rule provider %q", scope)
	}
	spec := Catalog()
	spec.Phases = slices.DeleteFunc(spec.Phases, func(p string) bool { return !ScopeHasPhase(scope, p) })
	for i := range spec.RuleFields {
		if spec.RuleFields[i].Name == "phase" {
			spec.RuleFields[i].Enum = slices.Clone(spec.Phases)
			spec.RuleFields[i].Default = spec.Phases[0]
		}
	}
	actions := []Capability{}
	for _, cap := range spec.Actions {
		cap.Phases = slices.DeleteFunc(cap.Phases, func(p string) bool { return !scopeActionAllowed(scope, p, cap.ID) })
		if len(cap.Phases) == 0 {
			continue
		}
		for i, f := range cap.Fields {
			if cap.ID == "json_set" && f.Name == "value" {
				cap.Fields[i] = field("value", "value", f.Label, "max_output_tokens: integer 1..65536; thinking_level: minimal/low/medium/high/xhigh (model dependent); thinking_summaries: auto. Literal values only.", 1024, true)
				cap.Fields[i].Examples = []any{1024, "medium", "auto"}
			}
			if f.Name == "path" && (cap.ID == "json_set" || cap.ID == "text_replace") {
				paths := []string{geminiMaxOutput, geminiThinkingLevel, geminiThinkingSummaries}
				if cap.ID == "text_replace" {
					paths = []string{geminiText}
				}
				cap.Fields[i] = field("path", "pointer", f.Label, "Native Google Interactions JSON pointer.", paths[0], true, paths...)
			}
		}
		actions = append(actions, cap)
	}
	spec.Actions = actions
	spec.Conditions = slices.DeleteFunc(spec.Conditions, func(c Capability) bool { return c.ID == "test" })
	for i := range spec.Conditions {
		spec.Conditions[i].Phases = slices.Clone(spec.Phases)
		for j, f := range spec.Conditions[i].Fields {
			if f.Name == "source" {
				spec.Conditions[i].Fields[j].Enum = []string{"current", "original", "context"}
			}
		}
	}
	spec.ValueExpressions = slices.DeleteFunc(spec.ValueExpressions, func(c Capability) bool { return c.ID != "literal" && c.ID != "literal_escape" })
	for i := range spec.ValueExpressions {
		spec.ValueExpressions[i].Phases = slices.Clone(spec.Phases)
	}
	spec.ContextFields = slices.DeleteFunc(spec.ContextFields, func(f FieldSpec) bool {
		return !slices.Contains(sharedFacts, "/"+f.Name) && !(scope == ScopeGemini && f.Name == "event_type")
	})
	base := func(id, name, phase string, when Condition, a Action) Rule {
		return Rule{SchemaVersion: SchemaVersion, ID: id, Name: name, Enabled: true, Priority: 100, Phase: phase, When: when, Actions: []Action{a}, OnError: OnErrorAbort}
	}
	if scope == ScopeCommon {
		spec.Examples = []Rule{base("common-block-model", "Block a specific model before routing", PhaseClientRequest, Condition{Op: "eq", Source: "context", Path: "/model", Value: "example-restricted-model"}, Action{ID: "reject", Type: "reject_request", Params: map[string]any{"status": 403, "message": "Model not permitted"}})}
	} else {
		spec.Examples = []Rule{
			base("gemini-output-limit", "Set the Gemini output limit", PhaseRequest, Condition{Op: "always"}, Action{ID: "limit", Type: "json_set", Params: map[string]any{"path": geminiMaxOutput, "value": 1024, "create_parents": true}}),
			base("gemini-visible-text", "Replace visible Gemini text", PhaseResponseEvent, Condition{Op: "always"}, Action{ID: "replace", Type: "text_replace", Params: map[string]any{"path": geminiText, "pattern": "before", "replacement": "after"}}),
			base("gemini-thinking-level", "Choose a Gemini thinking level", PhaseRequest, Condition{Op: "always"}, Action{ID: "level", Type: "json_set", Params: map[string]any{"path": geminiThinkingLevel, "value": "medium", "create_parents": true}}),
		}
	}
	return spec, nil
}
