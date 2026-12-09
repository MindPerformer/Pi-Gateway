package api

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"path"
	"slices"
	"sort"
	"strings"

	"pi-gateway/internal/rules"
	"pi-gateway/internal/store"
)

// Each registered provider owns its catalog, continuation namespace and native
// execution. Ingress authenticates, applies public policy and dispatches ONCE;
// an unavailable account, rejection or stream error never selects a new provider.
type responsesAdapter interface {
	providerID() string
	fixedModelIDs() []string
	reservesModel(string) bool
	ownsParent(string) bool
	visibleModels(context.Context, *Server, *store.APIKey) ([]store.CatalogModel, error)
	serveHTTP(*Server, http.ResponseWriter, *http.Request, providerRequest)
	serveWS(*Server, context.Context, *wsFrameWriter, *http.Request, providerRequest) error
}

// Some providers discover names at runtime instead of publishing a fixed plan.
// Model ownership is deliberately distinct from key/account authorization.
type discoveredCatalog interface {
	declaredModels(context.Context, *Server) (map[string]bool, error)
}

// Legacy open catalogs can allow explicitly configured or well-known custom
// names before upstream discovery. This is an admission policy, not a retry.
type openCatalog interface {
	discoveredCatalog
	acceptsUndiscovered(model string, explicitlyConfigured, soleProvider bool) bool
}

type providerRequest struct {
	key                         *store.APIKey
	body                        map[string]any
	raw, envelope               []byte
	model                       string // bare upstream ID, independent of public alias
	publicModel, pinnedProvider string
	settings                    *store.Settings // stable model mapping for this exchange
}

// ChatGPT's existing rule and normalization pipelines resolve mappings during
// normalization. Strip a provider qualifier ONLY from the chosen admin entry;
// leave raw client input, captures, map sharing and one-hop alias semantics intact.
func (in providerRequest) chatGPTSettings() *store.Settings {
	if in.pinnedProvider == "" {
		return in.settings
	}
	rt := *in.settings
	rt.ModelMappings = maps.Clone(rt.ModelMappings)
	rt.ModelMappings[in.publicModel] = in.model
	return &rt
}

func providerError(status int, code, message string) *apiError {
	typ := "invalid_request_error"
	if status >= 500 {
		typ = "server_error"
	}
	if status == 429 {
		typ = "rate_limit_error"
	}
	return &apiError{Status: status, Type: typ, Code: code, Message: message}
}

func unauthorizedResponses() *apiError {
	return &apiError{Status: http.StatusUnauthorized, Type: "invalid_request_error", Message: "invalid or missing API key"}
}

// Only configured alias targets may contain a registered provider qualifier.
// Clients continue to send bare model IDs and names of public aliases.
func (s *Server) target(model string, mappings map[string]string) (id, provider string) {
	target := mappings[model]
	if target == "" {
		return model, ""
	}
	prefix, id, split := strings.Cut(target, ":")
	if split {
		for _, adapter := range s.providers {
			if prefix == adapter.providerID() {
				return id, prefix
			}
		}
	}
	return target, ""
}

func (s *Server) publicModelName(name string) bool {
	prefix, _, found := strings.Cut(name, ":")
	if !found {
		return true
	}
	for _, p := range s.providers {
		if p.providerID() == prefix {
			return false
		}
	}
	return true
}

func (s *Server) routeResponses(r *http.Request, key *store.APIKey, body map[string]any, raw, frame []byte) (responsesAdapter, providerRequest, *apiError) {
	rt := s.settings.Get()
	in := providerRequest{key: key, body: body, raw: raw, envelope: frame, settings: rt, publicModel: stringField(body, "model")}
	if policyErr := s.applyCommonProviderRules(r, key, body); policyErr != nil {
		return nil, in, policyErr
	}
	if in.publicModel == "" {
		in.publicModel = rt.DefaultModel
	}
	in.model, in.pinnedProvider = s.target(in.publicModel, rt.ModelMappings)
	if in.model == "" && (in.publicModel != "" || in.pinnedProvider != "") {
		return nil, in, unknownProviderModel()
	}
	if !s.publicModelName(in.publicModel) || !s.publicModelName(in.model) {
		return nil, in, unknownProviderModel()
	}

	provider, err := s.resolveProvider(r.Context(), in)
	if err != nil {
		return nil, in, err
	}
	parent := stringField(body, "previous_response_id")
	if parent != "" {
		for _, p := range s.providers {
			if p.ownsParent(parent) && p.providerID() != provider.providerID() {
				return nil, in, providerError(400, "continuation_model_mismatch", "The model and previous response belong to different providers.")
			}
		}
	}
	return provider, in, nil
}

func unknownProviderModel() *apiError {
	return providerError(404, "model_not_found", "No provider advertises this model. Check /v1/models or configure a model alias.")
}

func ambiguousProviderModel() *apiError {
	return providerError(409, "ambiguous_model", "Multiple providers advertise this model. Use an alias with a provider-qualified target.")
}

func (s *Server) resolveProvider(ctx context.Context, in providerRequest) (responsesAdapter, *apiError) {
	configured := in.settings.ModelMappings[in.publicModel] != "" || in.publicModel == in.settings.DefaultModel
	var fixed, dynamic []responsesAdapter
	var legacy responsesAdapter
	var openCount int
	reserved := false
	for _, p := range s.providers {
		reserved = reserved || p.reservesModel(in.model)
		if in.pinnedProvider != "" && p.providerID() != in.pinnedProvider {
			continue
		}
		if slices.Contains(p.fixedModelIDs(), in.model) {
			fixed = append(fixed, p)
		}
		if _, ok := p.(discoveredCatalog); ok {
			dynamic = append(dynamic, p)
		}
		if _, ok := p.(openCatalog); ok {
			openCount++
			legacy = p
		}
	}
	// Never guess between two open catalogs. Exact declarations still work.
	if openCount != 1 {
		legacy = nil
	}
	// No other provider can claim these well-known/explicit native IDs. Do
	// not fetch or scan the model directory on ordinary ChatGPT exchanges.
	if in.model == "" {
		// An old, single-provider ruleset may fill the model itself. Preserve
		// that behavior only when this key cannot choose another provider.
		if legacy != nil {
			only, err := s.onlyReachableProvider(ctx, legacy, in.key)
			if err != nil {
				return nil, err
			}
			if only {
				return legacy, nil
			}
		}
		return nil, &apiError{Status: 400, Type: "invalid_request_error", Message: "no model specified and no default model configured"}
	}
	if len(fixed) == 0 && len(dynamic) == 1 && legacy != nil && !reserved && legacy.(openCatalog).acceptsUndiscovered(in.model, configured, len(s.providers) == 1) {
		return legacy, nil
	}
	claimed := make(map[string]responsesAdapter, len(fixed))
	for _, p := range fixed {
		claimed[p.providerID()] = p
	}
	for _, p := range dynamic {
		ids, err := p.(discoveredCatalog).declaredModels(ctx, s)
		if err != nil {
			return nil, providerError(500, "model_catalog_unavailable", "Could not resolve the provider model catalog.")
		}
		if ids[in.model] {
			claimed[p.providerID()] = p
		}
	}
	if len(claimed) > 1 {
		return nil, ambiguousProviderModel()
	}
	for _, p := range claimed {
		return p, nil
	}

	// A provider that reserves a family (e.g. an Ultra plan with four fixed
	// models) never leaks a typo, an unavailable tier or a new SKU to ChatGPT.
	if reserved || legacy == nil {
		return nil, unknownProviderModel()
	}
	// Preserve independent, legacy ChatGPT installations even when the server
	// has wired a Gemini service but no Gemini account is usable by this key.
	// This narrow path is only reached for *unlisted*, opaque model IDs.
	only, err := s.onlyReachableProvider(ctx, legacy, in.key)
	if err != nil {
		return nil, err
	}
	if only {
		return legacy, nil
	}
	return nil, unknownProviderModel()
}

// Failure to determine another provider's availability must NOT grant access to
// the legacy single-provider compatibility path.
func (s *Server) onlyReachableProvider(ctx context.Context, candidate responsesAdapter, key *store.APIKey) (bool, *apiError) {
	for _, p := range s.providers {
		if p.providerID() == candidate.providerID() {
			continue
		}
		models, err := p.visibleModels(ctx, s, key)
		if err != nil {
			return false, providerError(500, "model_catalog_unavailable", "Could not resolve the provider model catalog.")
		}
		if len(models) > 0 {
			return false, nil
		}
	}
	return true, nil
}

// The two public list formats project the same key-authorized provider views.
// Hidden or disabled providers still own their declared IDs: an ambiguous bare
// name is never advertised, while an explicitly scoped alias can be listed.
func (s *Server) providerModelEntries(ctx context.Context, key *store.APIKey, mappings map[string]string, codex bool) ([]map[string]json.RawMessage, *apiError) {
	byProvider := make(map[string]map[string]store.CatalogModel)
	owner := make(map[string]string)
	names := make(map[string]bool)
	for _, p := range s.providers {
		pid := p.providerID()
		claim := func(id string) {
			if previous, seen := owner[id]; seen && previous != pid {
				owner[id] = ""
			} else {
				owner[id] = pid
			}
		}
		for _, id := range p.fixedModelIDs() {
			claim(id)
		}
		if d, ok := p.(discoveredCatalog); ok && len(s.providers) > 1 {
			ids, err := d.declaredModels(ctx, s)
			if err != nil {
				return nil, providerError(500, "model_catalog_unavailable", "Could not load provider models.")
			}
			for id := range ids {
				claim(id)
			}
		}
		models, err := p.visibleModels(ctx, s, key)
		if err != nil {
			var apiErr *apiError
			if errors.As(err, &apiErr) {
				return nil, apiErr
			}
			return nil, providerError(500, "model_catalog_unavailable", "Could not load provider models.")
		}
		visible := make(map[string]store.CatalogModel, len(models))
		for _, m := range models {
			visible[m.ID] = m
			names[m.ID] = true
			claim(m.ID)
		}
		byProvider[pid] = visible
	}
	for alias := range mappings {
		if strings.TrimSpace(alias) != "" {
			names[alias] = true
		}
	}
	ordered := make([]string, 0, len(names))
	for id := range names {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)
	out := make([]map[string]json.RawMessage, 0, len(ordered))
	for _, public := range ordered {
		if !s.publicModelName(public) {
			continue
		}
		id, pid := s.target(public, mappings)
		if pid == "" {
			pid = owner[id]
		}
		if m, ok := byProvider[pid][id]; ok {
			out = append(out, publicModelEntry(m, public, codex))
		}
	}
	return out, nil
}

func (s *Server) applyCommonProviderRules(r *http.Request, key *store.APIKey, body map[string]any) *apiError {
	engine, _, err := s.ruleService.LoadScope(r.Context(), "common")
	if err != nil {
		return providerError(500, "rules_unavailable", "Could not load public request rules.")
	}
	if engine == nil {
		return nil
	}
	protocol := "sse"
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		protocol = "ws"
	}
	model := stringField(body, "model")
	res, err := engine.Apply(r.Context(), rules.PhaseClientRequest, &rules.Input{Body: body, ClientBody: body, Model: model, Context: map[string]any{"api_key_id": key.ID, "request_path": path.Clean(r.URL.Path), "request_method": r.Method, "client_protocol": protocol, "original_model": model}})
	if err != nil {
		return providerError(400, "common_rule_error", "A public request rule could not be applied.")
	}
	if res.Blocked {
		return providerError(res.Status, "blocked_by_rule", res.Reason)
	}
	return nil
}
