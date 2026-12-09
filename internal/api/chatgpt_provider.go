package api

import (
	"context"
	"encoding/json"
	"net/http"

	"pi-gateway/internal/capture"
	"pi-gateway/internal/upstream"
	"slices"
	"sort"
	"strings"
	"sync"

	"pi-gateway/internal/store"
)

// chatGPTBackend owns the existing ChatGPT Responses path, including its
// optional Codex credential, compaction, transport recovery and WS lifecycle.
// It discovers model IDs from ChatGPT account catalogs, not from Gemini.
type chatGPTBackend struct {
	mu       sync.Mutex
	revision string
	models   map[string]bool // immutable snapshot of ownership, never visibility/authorization
}

func (*chatGPTBackend) providerID() string        { return store.ChatGPTProvider }
func (*chatGPTBackend) fixedModelIDs() []string   { return nil }
func (*chatGPTBackend) reservesModel(string) bool { return false }

// Upstream ChatGPT response IDs are opaque; its scoped continuation resolver
// validates them when selected. Do not claim every ID with a resp_ prefix.
func (*chatGPTBackend) ownsParent(string) bool { return false }

func (*chatGPTBackend) acceptsUndiscovered(id string, configured, soleProvider bool) bool {
	if id == "" {
		return false
	}
	if configured || soleProvider {
		return true
	}
	return id == "codex-mini-latest" || id == "chat-latest" || strings.HasPrefix(id, "gpt-") || strings.HasPrefix(id, "chatgpt-") || openAIReasoningModelName(id)
}
func openAIReasoningModelName(id string) bool {
	prefix, _, _ := strings.Cut(id, "-")
	if len(prefix) < 2 || prefix[0] != 'o' {
		return false
	}
	for _, c := range prefix[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func (b *chatGPTBackend) declaredModels(ctx context.Context, s *Server) (map[string]bool, error) {
	rev, err := s.store.CatalogRevision(ctx)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.models != nil && b.revision == rev {
		return b.models, nil
	}
	models, err := s.store.ChatGPTModelIDs(ctx)
	if err != nil {
		return nil, err
	}
	b.revision, b.models = rev, models
	return models, nil
}

func (*chatGPTBackend) visibleModels(ctx context.Context, s *Server, key *store.APIKey) ([]store.CatalogModel, error) {
	candidates, err := s.store.EligibleAccountsForKey(ctx, key)
	if err != nil {
		return nil, providerError(500, "model_catalog_unavailable", "could not load the account model scope")
	}
	// Deterministic merge across accounts. All key, group, disabled-model and
	// account health decisions stay live; only public catalog metadata is cached.
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].ID < candidates[j].ID })
	ids := modelCatalogAccountIDs(candidates)
	restrictions, err := s.store.DisabledModelsForAccounts(ctx, ids, key)
	if err != nil {
		return nil, providerError(500, "model_catalog_unavailable", "could not load model restrictions")
	}
	catalogs, err := s.loadModelCatalogs(ctx, ids)
	if err != nil {
		return nil, providerError(500, "model_catalog_unavailable", "could not load an account model catalog")
	}
	available := map[string]store.CatalogModel{}
	mergeVisibleCatalogs(ids, restrictions, catalogs, available)
	out := make([]store.CatalogModel, 0, len(available))
	for _, model := range available {
		out = append(out, model)
	}
	return out, nil
}

func (*chatGPTBackend) serveHTTP(s *Server, w http.ResponseWriter, r *http.Request, in providerRequest) {
	ctx := r.Context()
	p, apiErr := s.prepareChatGPT(ctx, r, in, "sse")
	if apiErr != nil {
		if p != nil {
			writeError(captureJSONResponse(w, p.Recorder, "error"), apiErr)
			s.finish(context.WithoutCancel(ctx), p, outcomeFor(apiErr, ctx), apiErr)
		} else {
			writeError(w, apiErr)
		}
		return
	}

	outcome := store.OutcomeOK
	var runErr error
	defer func() { s.finish(context.WithoutCancel(ctx), p, outcome, runErr) }()

	req, err := s.newUpstreamRequest(ctx, p)
	if err != nil {
		if canceled := ctx.Err(); canceled != nil {
			err = canceled
		}
		outcome, runErr = outcomeFor(err, ctx), err
		if ctx.Err() == nil && !isDownstreamClosed(err) {
			writeError(captureJSONResponse(w, p.Recorder, "error"), errorFromUpstream(err))
		}
		return
	}

	if p.WantsStream {
		outcome, runErr = s.serveSSE(w, ctx, p, req)
		return
	}
	outcome, runErr = s.serveAggregated(w, ctx, p, req)
}

func (*chatGPTBackend) serveWS(s *Server, exchangeCtx context.Context, writer *wsFrameWriter, r *http.Request, in providerRequest) error {
	p, apiErr := s.prepareChatGPT(exchangeCtx, r, in, "ws")
	if p != nil && p.Recorder != nil && len(in.envelope) > 0 {
		// Retain the exact client response.create envelope even if policy blocks it.
		p.Recorder.OnFrame(capture.DirClientIn, "ws_frame", "response.create", in.envelope, nil)
	}
	if apiErr != nil {
		s.rejectPreparedWS(exchangeCtx, writer, p, apiErr)
		return apiErr
	}

	outcome := store.OutcomeOK
	var runErr error
	defer func() { s.finish(context.WithoutCancel(exchangeCtx), p, outcome, runErr) }()

	req, err := s.newUpstreamRequest(exchangeCtx, p)
	if err != nil {
		if canceled := exchangeCtx.Err(); canceled != nil {
			err = canceled
		}
		outcome, runErr = outcomeFor(err, exchangeCtx), err
		if exchangeCtx.Err() != nil || isDownstreamClosed(err) {
			return err
		}
		frame, _ := json.Marshal(streamErrorPayload(err, p.ResponseHeaders))
		if werr := writer.write(exchangeCtx, frame); werr == nil && p.Recorder != nil {
			p.Recorder.OnFrame(capture.DirClientOut, "ws_frame", "error", frame, nil)
		}
		return err
	}

	delivery := &wsDelivery{writer: writer, prepared: p, first: true}
	_, err = s.streamWith429Retry(exchangeCtx, p, req, func(event *upstream.Event) error { return delivery.onEvent(exchangeCtx, event) })
	if err != nil {
		outcome, runErr = outcomeFor(err, exchangeCtx), err
		if exchangeCtx.Err() != nil || isDownstreamClosed(err) || delivery.errorForwarded {
			return err
		}
		frame, _ := json.Marshal(streamErrorPayload(err, p.ResponseHeaders))
		if werr := writer.write(exchangeCtx, frame); werr == nil && p.Recorder != nil {
			p.Recorder.OnFrame(capture.DirClientOut, "ws_frame", "error", frame, nil)
		}
		return err
	}
	return nil
}

// Provider-native rewrites and summary compaction cannot move a turn into
// another provider or send a qualified administrator route token on the wire.
func (s *Server) allowChatGPTRewrite(selected, final string) *apiError {
	if !s.publicModelName(final) {
		return providerError(400, "provider_model_mismatch", "A ChatGPT rule or compaction setting selected a provider-qualified model.")
	}
	if final == selected {
		return nil
	}
	for _, other := range s.providers {
		if other.providerID() != store.ChatGPTProvider && (other.reservesModel(final) || slices.Contains(other.fixedModelIDs(), final)) {
			return providerError(400, "provider_model_mismatch", "A ChatGPT rule or compaction setting cannot select another provider's model.")
		}
	}
	return nil
}
