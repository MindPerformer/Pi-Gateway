package api

import (
	"context"
	"net/http"
	"path"
	"strings"

	"pi-gateway/internal/rules"
	"pi-gateway/internal/store"
)

// Responses adapters implement ingress framing and publish their model catalog.
// ChatGPT deliberately keeps its existing handler, rules and WS state machine.
type responsesAdapter interface {
	claimsModel(string) bool
	ownsParent(string) bool
	modelIDs() []string
	visibleModels(context.Context, *store.APIKey) ([]store.CatalogModel, error)
	serveHTTP(*Server, http.ResponseWriter, *http.Request, map[string]any, []byte, string)
	serveWS(*Server, context.Context, *wsFrameWriter, *http.Request, map[string]any, []byte, []byte, string) error
}

func (s *Server) providerRoute(body map[string]any) (responsesAdapter, string, *apiError) {
	rt := s.settings.Get()
	model := stringField(body, "model")
	if model == "" {
		model = rt.DefaultModel
	}
	if target := rt.ModelMappings[model]; target != "" {
		model = target
	}
	parent := stringField(body, "previous_response_id")
	var match responsesAdapter
	for _, provider := range s.providers {
		if !provider.claimsModel(model) && !provider.ownsParent(parent) {
			continue
		}
		if match != nil {
			return nil, model, geminiError(409, "ambiguous_model", "This model or continuation matches multiple providers. Configure a unique alias.")
		}
		match = provider
	}
	return match, model, nil
}

func (s *Server) mergeProviderCatalog(ctx context.Context, key *store.APIKey, available map[string]store.CatalogModel, observed map[string]bool) error {
	claims := make(map[string]int)
	for _, provider := range s.providers {
		for _, model := range provider.modelIDs() {
			claims[model]++
			delete(available, model)
		}
	}
	for _, provider := range s.providers {
		models, err := provider.visibleModels(ctx, key)
		if err != nil {
			return err
		}
		for _, model := range models {
			if claims[model.ID] != 1 {
				continue
			}
			available[model.ID], observed[model.ID] = model, true
		}
	}
	return nil
}

func (s *Server) applyCommonProviderRules(r *http.Request, body map[string]any) *apiError {
	engine, _, err := s.ruleService.LoadScope(r.Context(), "common")
	if err != nil {
		return geminiError(500, "rules_unavailable", "Could not load public request rules.")
	}
	if engine == nil {
		return nil
	}
	key, err := s.authenticate(r.Context(), r)
	if err != nil {
		return geminiError(401, "invalid_api_key", "Invalid or missing API key.")
	}
	protocol := "sse"
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		protocol = "ws"
	}
	model := stringField(body, "model")
	res, err := engine.Apply(r.Context(), rules.PhaseClientRequest, &rules.Input{Body: body, ClientBody: body, Model: model, Context: map[string]any{"api_key_id": key.ID, "request_path": path.Clean(r.URL.Path), "request_method": r.Method, "client_protocol": protocol, "original_model": model}})
	if err != nil {
		return geminiError(400, "common_rule_error", "A public request rule could not be applied.")
	}
	if res.Blocked {
		return geminiError(res.Status, "blocked_by_rule", res.Reason)
	}
	return nil
}
