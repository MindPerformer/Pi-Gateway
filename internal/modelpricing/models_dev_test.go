package modelpricing

import (
	"reflect"
	"strings"
	"testing"

	"pi-gateway/internal/pricing"
)

func parseModelsDevModel(t *testing.T, entry string) (pricing.ModelPrice, []string) {
	t.Helper()
	result, err := parseModelsDev([]byte(`{"openai":{"models":{"fixture":` + entry + `}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Models) != 1 {
		t.Fatalf("got %d models, want 1", len(result.Models))
	}
	model := result.Models[0]
	return model, result.Warnings[model.Model]
}

func TestModelsDevServiceModesAndContextRates(t *testing.T) {
	model, warnings := parseModelsDevModel(t, `{
		"id":"gpt-fixture","name":"Fixture",
		"cost":{"input":8,"output":40,"cache_read":0.4,"cache_write":10,
			"tiers":[{"input":16,"output":60,"cache_read":0.8,"cache_write":20,"tier":{"type":"context","size":272000}}],
			"context_over_200k":{"input":99,"output":999}},
		"experimental":{"modes":{
			"vendor-fast":{"cost":{"input":20,"output":70,"cache_read":0.8,"cache_write":20},"provider":{"body":{"service_tier":"priority"}}},
			"flex":{"cost":{"input":4,"output":20,"cache_read":0.2,"cache_write":5},"provider":{"body":{"service_tier":"flex"}}},
			"ultrafast":{"cost":{"input":48,"output":240,"cache_read":2.4,"cache_write":60},"provider":{"body":{"service_tier":"ultrafast"}}},
			"pro":{"provider":{"body":{"reasoning":{"mode":"pro"}}}}
		}}
	}`)
	if len(warnings) != 0 {
		t.Fatalf("fully described source cannot auto-apply: %v", warnings)
	}
	if model.Model != "gpt-fixture" || model.ContextMode != "custom" || model.ContextThreshold != 272000 || model.ContextComparison != "gt" {
		t.Fatalf("modern context boundary was not retained: %+v", model)
	}
	expected := map[string]struct {
		got  *pricing.DecimalRates
		want pricing.DecimalRates
	}{
		"standard":       {model.Standard, pricing.DecimalRates{Input: "8", Output: "40", CachedInput: "0.4", CacheWrite: "10"}},
		"long_standard":  {model.LongStandard, pricing.DecimalRates{Input: "16", Output: "60", CachedInput: "0.8", CacheWrite: "20"}},
		"fast":           {model.Fast, pricing.DecimalRates{Input: "20", Output: "70", CachedInput: "0.8", CacheWrite: "20"}},
		"long_fast":      {model.LongFast, pricing.DecimalRates{Input: "40", Output: "105", CachedInput: "1.6", CacheWrite: "40"}},
		"long_flex":      {model.LongFlex, pricing.DecimalRates{Input: "8", Output: "30", CachedInput: "0.4", CacheWrite: "10"}},
		"ultrafast":      {model.Ultrafast, pricing.DecimalRates{Input: "48", Output: "240", CachedInput: "2.4", CacheWrite: "60"}},
		"long_ultrafast": {model.LongUltrafast, pricing.DecimalRates{Input: "96", Output: "360", CachedInput: "4.8", CacheWrite: "120"}},
	}
	for name, rates := range expected {
		if rates.got == nil || *rates.got != rates.want {
			t.Errorf("%s = %+v, want %+v", name, rates.got, rates.want)
		}
	}
}

func TestModelsDevExplicitModeContextAndInheritedFields(t *testing.T) {
	model, warnings := parseModelsDevModel(t, `{
		"cost":{"input":2,"output":10,"cache_read":0.1,
			"tiers":[{"input":4,"tier":{"type":"context","size":272000}}]},
		"experimental":{"modes":{
			"ultrafast":{"cost":{"input":12,"output":60,"cache_read":0.6,
				"tiers":[{"input":36,"output":120,"tier":{"type":"context","size":272000}}]},
				"provider":{"body":{"service_tier":"ultrafast"}}}
		}}
	}`)
	if len(warnings) != 0 {
		t.Fatal(warnings)
	}
	if *model.LongStandard != (pricing.DecimalRates{Input: "4", Output: "10", CachedInput: "0.1", CacheWrite: "0"}) {
		t.Fatalf("omitted context fields should inherit standard rates: %+v", model.LongStandard)
	}
	if *model.LongUltrafast != (pricing.DecimalRates{Input: "36", Output: "120", CachedInput: "0.6", CacheWrite: "0"}) {
		t.Fatalf("explicit mode context should take precedence over inferred scaling: %+v", model.LongUltrafast)
	}
}

func TestModelsDevOmittedCacheAndCostlessMode(t *testing.T) {
	model, warnings := parseModelsDevModel(t, `{"cost":{"input":30,"output":180},"experimental":{"modes":{"ultrafast":{"provider":{"body":{"service_tier":"ultrafast"}}}}}}`)
	if model.Standard.CachedInput != "0" || model.Standard.CacheWrite != "0" || model.Ultrafast != nil || model.ContextMode != "same" {
		t.Fatalf("cache defaults or costless mode changed: %+v", model)
	}
	if len(warnings) != 0 {
		t.Fatalf("ordinary omitted cache prices should not block source updates: %v", warnings)
	}
}

func TestModelsDevLegacyContextWithoutModernTiers(t *testing.T) {
	model, warnings := parseModelsDevModel(t, `{"cost":{"input":2.5,"output":15,"context_over_200k":{"input":5,"output":22.5}}}`)
	if model.ContextThreshold != 200000 || model.ContextComparison != "gt" || model.LongStandard.Input != "5" || len(warnings) != 0 {
		t.Fatalf("legacy context not preserved: %+v, %v", model, warnings)
	}
}

func TestModelsDevUnsupportedMultipleContextBoundariesStayUnknown(t *testing.T) {
	for _, entry := range []string{
		`{"cost":{"input":1,"output":2,"tiers":[{"input":2,"tier":{"type":"context","size":100000}},{"input":4,"tier":{"type":"context","size":200000}}]}}`,
		`{"cost":{"input":1,"output":2,"tiers":[{"input":2,"tier":{"type":"context","size":200000}}]},"experimental":{"modes":{"fast":{"cost":{"input":2,"output":4,"tiers":[{"input":6,"tier":{"type":"context","size":100000}}]},"provider":{"body":{"service_tier":"priority"}}}}}}`,
	} {
		model, warnings := parseModelsDevModel(t, entry)
		if model.ContextMode != "unpriced" || model.ContextThreshold != 100000 || len(warnings) == 0 {
			t.Fatalf("unrepresentable context prices silently flattened: %+v, %v", model, warnings)
		}
	}
}

func TestModelsDevMissingOutputRemainsUnknown(t *testing.T) {
	model, warnings := parseModelsDevModel(t, `{"cost":{"input":1}}`)
	if model.Standard.Output != "" || !strings.Contains(strings.Join(warnings, "\n"), "standard.output is unknown") {
		t.Fatalf("missing primary price became free: %+v, %v", model.Standard, warnings)
	}
}

func TestModelsDevRejectsDuplicateIDsAndInvalidNestedRates(t *testing.T) {
	for _, raw := range []string{
		`{"openai":{"models":{"first":{"id":"same","cost":{"input":1,"output":2}},"second":{"id":"same","cost":{"input":2,"output":4}}}}}`,
		`{"openai":{"models":{"m":{"cost":{"input":1,"output":2,"tiers":[{"input":-1,"tier":{"type":"context","size":272000}}]}}}}}`,
		`{"openai":{"models":{"m":{"cost":{"input":1,"output":2},"experimental":{"modes":{"ultrafast":{"cost":{"input":1e10000000,"output":6},"provider":{"body":{"service_tier":"ultrafast"}}}}}}}}}`,
	} {
		if _, err := parseModelsDev([]byte(raw)); err == nil {
			t.Fatalf("invalid source accepted: %s", raw)
		}
	}
}

func TestUltrafastMissingAndRemovedCoverageWarnings(t *testing.T) {
	complete := &pricing.DecimalRates{Input: "1", Output: "2", CachedInput: "0", CacheWrite: "0"}
	before := pricing.ModelPrice{Model: "fixture", Standard: complete, Ultrafast: complete, LongUltrafast: complete}
	missing := before
	missing.Ultrafast = &pricing.DecimalRates{Input: "3", Output: "6", CacheWrite: "0"}
	missing.LongUltrafast = &pricing.DecimalRates{Input: "6", Output: "9", CachedInput: "0"}
	if got, want := missingWarnings(missing), []string{"long_ultrafast.cache_write is unknown", "ultrafast.cached_input is unknown"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("missing Ultrafast rates not surfaced: %v, want %v", got, want)
	}
	after := before
	after.Ultrafast, after.LongUltrafast = nil, nil
	warnings := strings.Join(riskWarnings(&before, after), "\n")
	if !strings.Contains(warnings, "coverage removed: ultrafast") || !strings.Contains(warnings, "coverage removed: long_ultrafast") {
		t.Fatalf("removed Ultrafast rates not surfaced: %v", warnings)
	}
}
