package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"pi-gateway/internal/store"
)

func TestModelsCodexCompleteEntrySurvivesIncompletePeers(t *testing.T) {
	h := newHarness(t, http.NotFoundHandler(), "sse")
	ctx := t.Context()
	raw := `{"slug":"gpt-6.3-astra","display_name":"GPT-6.3 Astra","visibility":"list","supported_in_api":true,"priority":1,"shell_type":"disabled","supported_reasoning_levels":[],"support_verbosity":false,"truncation_policy":{"mode":"tokens","limit":10000},"experimental_supported_tools":[],"input_modalities":["text","image","audio"],"base_instructions":"Fixture only."}`
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SaveAccountModelCatalog(ctx, h.accountID, &store.ModelCatalog{FetchedAt: store.NowMS(), Models: []store.CatalogModel{
		{ID: "gpt-6.3-astra", Name: "GPT-6.3 Astra", Metadata: m},
		{ID: "chatgpt-id-only"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.PatchAccountManagementFields(ctx, h.accountID, store.AccountManagementPatch{SupplementalModels: []string{"manual"}}); err != nil {
		t.Fatal(err)
	}
	if got := readModelEntries(t, h, ""); len(got) != 3 {
		t.Fatalf("OpenAI list lost entries: %v", got)
	}
	got := readModelEntries(t, h, "?client_version=0.177.3")
	if len(got) != 1 || got[0]["slug"] != "gpt-6.3-astra" || got[0]["visibility"] != "list" || got[0]["base_instructions"] != "Fixture only." {
		t.Fatalf("invalid peer contaminated the native catalog: %v", got)
	}
}
