package admin

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"pi-gateway/internal/rules"
	"pi-gateway/internal/rulesruntime"
	"pi-gateway/internal/store"
)

func TestProviderRulesCRUDAndRuntimeSnapshots(t *testing.T) {
	st, mux := newRulesAdmin(t, false)
	svc := rulesruntime.New(st)
	requireVersion := func(scope string, want int64) {
		t.Helper()
		ns, err := st.RulesFor(scope)
		if err != nil {
			t.Fatal(err)
		}
		v, err := ns.Version(t.Context())
		if err != nil || v != want {
			t.Fatalf("%s version=%d, want %d: %v", scope, v, want, err)
		}
	}
	g, gv, err := svc.LoadScope(t.Context(), "gemini")
	if err != nil || gv != 0 || g != nil {
		t.Fatalf("empty gemini=%p@%d %v", g, gv, err)
	}
	for _, scope := range []string{"gemini", "common"} {
		out := ruleHTTP(t, mux, "GET", "/api/rules?provider="+scope, "", 200)
		if string(out["rules"]) != "[]" || string(out["version"]) != "0" {
			t.Fatalf("generated a default or revision in %s: %s", scope, out)
		}
		ruleHTTP(t, mux, "GET", "/api/rules/schema?provider="+scope, "", 200)
	}
	requireVersion("chatgpt", 0)
	for _, qp := range []string{"provider=", "provider=unknown", "provider=chatgpt&provider=gemini"} {
		ruleHTTP(t, mux, "GET", "/api/rules?"+qp, "", 400)
	}
	common, _ := rules.ScopeCatalog("common")
	gemini, _ := rules.ScopeCatalog("gemini")
	draft := func(r rules.Rule) string {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	ruleHTTP(t, mux, "POST", "/api/rules?provider=gemini", fmt.Sprintf(`{"expected_version":0,"rule":%s}`, draft(common.Examples[0])), 400)
	create := func(scope string, def rules.Rule, version int64) rules.Rule {
		out := ruleHTTP(t, mux, "POST", "/api/rules?provider="+scope, fmt.Sprintf(`{"expected_version":%d,"rule":%s}`, version, draft(def)), 201)
		var saved rules.Rule
		if err := json.Unmarshal(out["rule"], &saved); err != nil || saved.ID == "" {
			t.Fatalf("invalid saved rule %s: %v", out["rule"], err)
		}
		return saved
	}
	first := create("gemini", gemini.Examples[0], 0)
	second := create("common", common.Examples[0], 0)
	requireVersion("common", 1)
	requireVersion("gemini", 1)
	requireVersion("chatgpt", 0)
	ruleHTTP(t, mux, "GET", "/api/rules/"+first.ID+"?provider=common", "", 404)
	ruleHTTP(t, mux, "DELETE", "/api/rules/"+second.ID+"?provider=gemini&expected_revision=1", "", 404)
	ruleHTTP(t, mux, "POST", "/api/rules?provider=gemini", fmt.Sprintf(`{"expected_version":0,"rule":%s}`, draft(gemini.Examples[1])), 409)
	g, gv, err = svc.LoadScope(t.Context(), "gemini")
	if err != nil || gv != 1 || !g.HasPhase(rules.PhaseRequest) || g.HasPhase(rules.PhaseClientRequest) {
		t.Fatalf("active gemini=%p@%d err=%v", g, gv, err)
	}
	c, cv, err := svc.LoadScope(t.Context(), "common")
	if err != nil || cv != 1 || !c.HasPhase(rules.PhaseClientRequest) || c.HasPhase(rules.PhaseRequest) {
		t.Fatalf("active common=%p@%d err=%v", c, cv, err)
	}
	secondEngine, _, err := svc.LoadScope(t.Context(), "gemini")
	if err != nil || g != secondEngine {
		t.Fatal("lost immutable cache", err)
	}
	path := "/api/rules/" + first.ID + "?provider=gemini"
	ruleHTTP(t, mux, "DELETE", path+"&expected_revision=1", "", 200)
	inactive, version, err := svc.LoadScope(t.Context(), "gemini")
	if err != nil || version != 2 || inactive != nil || !g.HasPhase(rules.PhaseRequest) {
		t.Fatalf("pinned stream mutated or stale cache: %p@%d %v", inactive, version, err)
	}
	requireVersion("chatgpt", 0)
	requireVersion("common", 1)
	legacy := ruleHTTP(t, mux, "GET", "/api/rules", "", 200)
	explicit := ruleHTTP(t, mux, "GET", "/api/rules?provider=chatgpt", "", 200)
	if string(legacy["rules"]) != string(explicit["rules"]) || !strings.Contains(string(legacy["rules"]), "default-drop-image-generation") {
		t.Fatal("ChatGPT migration or default selector changed")
	}
}

func TestProviderRulesSimulationAndCaptureIsolation(t *testing.T) {
	st, mux := newRulesAdmin(t, false)
	gemini, _ := rules.ScopeCatalog("gemini")
	raw, _ := json.Marshal(gemini.Examples[1])
	body := fmt.Sprintf(`{"rule":%s,"phase":"response_event","input":{"body":{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"before"}}}}`, raw)
	valid := ruleHTTP(t, mux, "POST", "/api/rules/simulate?provider=gemini", body, 200)
	if !strings.Contains(string(valid["result"]), `"text":"after"`) {
		t.Fatalf("native text sample: %s", valid)
	}
	ruleHTTP(t, mux, "POST", "/api/rules/simulate?provider=common", body, 400)
	level := gemini.Examples[2]
	level.Actions[0].Params["value"] = "xhigh"
	levelDraft, _ := json.Marshal(level)
	sim := func(sample string) map[string]json.RawMessage {
		return ruleHTTP(t, mux, "POST", "/api/rules/simulate?provider=gemini", fmt.Sprintf(`{"rule":%s,"phase":"request","input":{"body":%s}}`, levelDraft, sample), 200)
	}
	if failed := sim(`{"model":"gemini-4-carbon"}`); !strings.Contains(string(failed["error"]), "thinking_level") {
		t.Fatalf("preview missed model-specific restriction: %s", failed)
	}
	if good := sim(`{"model":"gemini-4-neon"}`); len(good["error"]) != 0 {
		t.Fatalf("preview rejected supported native level: %s", good)
	}
	if partial := sim("{}"); len(partial["warnings"]) == 0 {
		t.Fatal("preview silently claimed to validate an unspecified model")
	}

	ruleHTTP(t, mux, "POST", "/api/rules/simulate-capture?provider=gemini", "{}", 400)
	ruleHTTP(t, mux, "GET", "/api/middlewares?provider=gemini", "", 400)
	c := &store.Capture{Provider: "gemini", Outcome: store.OutcomeOK}
	if err := st.InsertCapture(t.Context(), c, 0); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetCapture(t.Context(), c.ID)
	if err != nil || got.Provider != "gemini" {
		t.Fatal("missing provider", got, err)
	}
	list, _, err := st.ListCaptures(t.Context(), store.CaptureFilter{})
	if err != nil || len(list) != 1 || list[0].Provider != "gemini" {
		t.Fatal("missing provider from light view", list, err)
	}
	req := fmt.Sprintf(`{"capture_id":%d,"rule":%s,"scope":"rule","phase":"request"}`, c.ID, httpRuleJSON("test", 10))
	out := ruleHTTP(t, mux, "POST", "/api/rules/simulate-capture", req, 422)
	if !strings.Contains(string(out["errors"]), "provider_mismatch") {
		t.Fatalf("Gemini capture replayed as ChatGPT: %s", out)
	}
}
