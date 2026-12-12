package modelpricing

import (
	"net/http"
	"os"
	"testing"
)

func TestModelsDevAstraAutoAppliesRates(t *testing.T) {
	data, err := os.ReadFile("testdata/models-dev-gpt-6.3-astra.json")
	if err != nil {
		t.Fatal(err)
	}
	s, src := fixtureSource(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})
	src.ID = makerSourceID
	src.Format = "models_dev"
	src.AutoApply = true
	if _, err := s.SaveSource(t.Context(), s.Revision(), src); err != nil {
		t.Fatal(err)
	}
	_, run, err := s.Sync(t.Context(), src.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "applied" || len(run.Items) != 1 {
		t.Fatalf("models.dev tariff didn't auto-apply: %s %+v", run.Status, run.Items)
	}
	const model = "gpt-6.3-astra"
	reopened, err := New(t.Context(), s.store, Options{})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := reopened.Snapshot()
	for _, tc := range []struct {
		tier                string
		input, output, cost int64
	}{
		{"standard", 1000, 100, 12_000},
		{"fast", 1000, 100, 24_000},
		{"standard", 272000, 100, 2_180_000},
		{"standard", 272001, 100, 4_358_016},
		{"fast", 272001, 100, 8_716_032},
	} {
		got := snapshot.Explain(model, tc.tier, nil, tc.input, 0, 0, tc.output)
		if got.TotalCostMicros == nil || *got.TotalCostMicros != tc.cost {
			t.Fatalf("model %s tier %s input %d: %+v", model, tc.tier, tc.input, got)
		}
	}
}

func TestModelsDevAudioRatesOnlyAcceptRepresentableAliases(t *testing.T) {
	for _, tc := range []struct {
		name, entry string
		warnings    int
	}{
		{"same amount in another decimal notation", `{"cost":{"input":8,"input_audio":8e0,"output":40}}`, 0},
		{"different audio input price", `{"cost":{"input":8,"input_audio":10,"output":40}}`, 1},
		{"malformed audio input price", `{"cost":{"input":8,"input_audio":{"value":8},"output":40}}`, 1},
		{"audio output remains unsupported", `{"cost":{"input":8,"input_audio":8,"output":40,"output_audio":40}}`, 1},
		{"same audio price in explicit context band", `{"cost":{"input":8,"output":40,"tiers":[{"tier":{"type":"context","size":272000},"input":16,"input_audio":16}]}}`, 0},
		{"different audio price in explicit context band", `{"cost":{"input":8,"output":40,"tiers":[{"tier":{"type":"context","size":272000},"input":16,"input_audio":8}]}}`, 1},
		{"different audio price in fast mode", `{"cost":{"input":8,"output":40},"experimental":{"modes":{"fast":{"cost":{"input":16,"input_audio":8,"output":80},"provider":{"body":{"service_tier":"priority"}}}}}}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model, warnings := parseModelsDevModel(t, tc.entry)
			if len(warnings) != tc.warnings || model.Standard.Input != "8" || model.Standard.Output != "40" {
				t.Fatalf("rates=%+v warnings=%v", model.Standard, warnings)
			}
		})
	}
}
