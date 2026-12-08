package modelpricing

import (
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"pi-gateway/internal/pricing"
)

func TestMakerQuotesSurviveFailedRunRetentionWithoutApplyingBilling(t *testing.T) {
	var rate atomic.Int64
	var fail atomic.Bool
	rate.Store(2)
	s, source := fixtureSource(t, func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			http.Error(w, "source unavailable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintf(w, `{"openai":{"models":{"gpt-6.1-sol":{"cost":{"input":%d,"output":10}},"maker-followed":{"cost":{"input":%d,"output":10}}}}}`, rate.Load(), rate.Load())
	})
	s.runLimit = 1
	source.Format = "models_dev"
	if _, err := s.SaveSource(t.Context(), s.Revision(), source); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveManual(t.Context(), s.Revision(), testPrice("gpt-6.1-sol", "0.1"), "test"); err != nil {
		t.Fatal(err)
	}
	revision, run, err := s.Sync(t.Context(), source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(t.Context(), revision, run.ID, []string{"maker-followed"}, "test"); err != nil {
		t.Fatal(err)
	}
	rate.Store(9)
	if _, _, err := s.Sync(t.Context(), source.ID); err != nil {
		t.Fatal(err)
	}
	check := func(current *Service) {
		t.Helper()
		requirePrice(t, current.Snapshot(), "gpt-6.1-sol", 0.1)
		requirePrice(t, current.Snapshot(), "maker-followed", 2)
		requirePrice(t, current.APISnapshot(), "gpt-6.1-sol", 9)
		requirePrice(t, current.APISnapshot(), "maker-followed", 9)
	}
	check(s)
	fail.Store(true)
	if _, _, err := s.Sync(t.Context(), source.ID); !errors.Is(err, ErrExternal) {
		t.Fatalf("expected failed source fetch, got %v", err)
	}
	if runs := s.Runs(); len(runs) != 1 || runs[0].Status != "failed" {
		t.Fatalf("successful quote run was not evicted: %+v", runs)
	}
	check(s)
	reloaded, err := New(t.Context(), s.store, Options{RunLimit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Revision() != s.Revision() {
		t.Fatal("reload changed revision")
	}
	check(reloaded)
}

func TestLegacyMakerQuotesMigrateBeforeRunPruning(t *testing.T) {
	_, st := testService(t)
	source := Source{ID: makerSourceID, URL: "https://models.dev/api.json", Format: "models_dev", Enabled: true, LastSuccessAt: 1}
	manual, approved, quote := testPrice("gpt-6.1-sol", "0.1"), testPrice("gpt-6.1-sol", "2"), testPrice("gpt-6.1-sol", "9")
	legacy := &state{
		Revision: 1,
		Models:   map[string]*modelState{"gpt-6.1-sol": {Model: "gpt-6.1-sol", Manual: &manual, External: map[string]pricing.ModelPrice{source.ID: approved}}},
		Sources:  map[string]Source{source.ID: source},
		Runs:     []SyncRun{{ID: "old-quote", SourceID: source.ID, SourceHash: sourceHash(source), CreatedAt: 2, Status: "pending", Items: []SyncItem{{Model: quote.Model, After: quote, Locked: true}}}},
	}
	if err := st.SavePricing(t.Context(), 0, encodeState(legacy), "test.legacy"); err != nil {
		t.Fatal(err)
	}
	s, err := New(t.Context(), st, Options{RunLimit: 1})
	if err != nil {
		t.Fatal(err)
	}
	requirePrice(t, s.APISnapshot(), "gpt-6.1-sol", 9)
	if _, _, err := s.Import(t.Context(), s.Revision(), testDocument(testPrice("other", "1"))); err != nil {
		t.Fatal(err)
	}
	for _, run := range s.Runs() {
		if run.ID == "old-quote" {
			t.Fatal("legacy run was not pruned")
		}
	}
	reloaded, err := New(t.Context(), st, Options{RunLimit: 1})
	if err != nil {
		t.Fatal(err)
	}
	requirePrice(t, reloaded.APISnapshot(), "gpt-6.1-sol", 9)
	requirePrice(t, reloaded.Snapshot(), "gpt-6.1-sol", 0.1)
}

func TestMakerQuotesRespectSourceIdentityAndDeletion(t *testing.T) {
	s, source := fixtureSource(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"openai":{"models":{"gpt-6.1-sol":{"cost":{"input":9,"output":10}}}}}`)
	})
	source.Format = "models_dev"
	if _, err := s.SaveSource(t.Context(), s.Revision(), source); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Sync(t.Context(), source.ID); err != nil {
		t.Fatal(err)
	}
	requirePrice(t, s.APISnapshot(), "gpt-6.1-sol", 9)
	source.Enabled = false
	if _, err := s.SaveSource(t.Context(), s.Revision(), source); err != nil {
		t.Fatal(err)
	}
	requirePrice(t, s.APISnapshot(), "gpt-6.1-sol", 2)
	source.Enabled = true
	if _, err := s.SaveSource(t.Context(), s.Revision(), source); err != nil {
		t.Fatal(err)
	}
	requirePrice(t, s.APISnapshot(), "gpt-6.1-sol", 9)
	originalURL := source.URL
	source.URL += "-changed"
	if _, err := s.SaveSource(t.Context(), s.Revision(), source); err != nil {
		t.Fatal(err)
	}
	requirePrice(t, s.APISnapshot(), "gpt-6.1-sol", 2)
	if _, err := s.DeleteSource(t.Context(), s.Revision(), source.ID); err != nil {
		t.Fatal(err)
	}
	source.URL = originalURL
	if _, err := s.SaveSource(t.Context(), s.Revision(), source); err != nil {
		t.Fatal(err)
	}
	// Review history remains, but recreating a deleted source does not revive it.
	if len(s.Runs()) == 0 {
		t.Fatal("fixture lost its old review run")
	}
	reloaded, err := New(t.Context(), s.store, Options{})
	if err != nil {
		t.Fatal(err)
	}
	requirePrice(t, reloaded.APISnapshot(), "gpt-6.1-sol", 2)
}
