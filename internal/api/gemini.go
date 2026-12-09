package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"pi-gateway/internal/capture"
	"pi-gateway/internal/providers/gemini"
	"pi-gateway/internal/rules"
	"pi-gateway/internal/store"
	"pi-gateway/internal/upstream"
)

// GeminiAccounts separates deployment-specific credentials and account policy
// from the stateless translator. No ChatGPT refresh, token, or WS pool is shared.
type GeminiAccounts interface {
	Eligible(context.Context, *store.APIKey) ([]*store.Account, error)
	Acquire(context.Context, *store.APIKey, string, int64) (*store.Account, func(), error)
	Authorize(context.Context, *store.Account) (bearer, userAgent string, err error)
}

type geminiBackend struct {
	accounts GeminiAccounts
	client   func(string) (*http.Client, error)
	endpoint string // fixed in production; tests replace it with a loopback server.
	sessions geminiSessions
}

const geminiResponsePrefix = "resp_pig_"

func (*geminiBackend) claimsModel(model string) bool { return gemini.HasModel(model) }
func (*geminiBackend) ownsParent(id string) bool     { return strings.HasPrefix(id, geminiResponsePrefix) }
func (*geminiBackend) modelIDs() []string            { return gemini.ModelIDs() }

func geminiError(status int, code, message string) *apiError {
	typ := "invalid_request_error"
	if status >= 500 {
		typ = "server_error"
	}
	if status == 429 {
		typ = "rate_limit_error"
	}
	return &apiError{Status: status, Type: typ, Code: code, Message: message}
}

func (b *geminiBackend) serveHTTP(s *Server, w http.ResponseWriter, r *http.Request, body map[string]any, raw []byte, model string) {
	stream := wantsStream(body)
	started := false
	p, response, terminal, runErr := b.runGemini(s, r.Context(), r, body, raw, nil, model, "sse", func(frame []byte) error {
		if !stream {
			return nil
		}
		if !started {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("X-Accel-Buffering", "no")
			started = true
		}
		setResponseWriteDeadline(w)
		if _, err := w.Write(formatSSEFrame(frame)); err != nil {
			return err
		}
		return http.NewResponseController(w).Flush()
	})
	if runErr != nil && !terminal && r.Context().Err() == nil {
		if !started {
			writeError(w, runErr)
		} else {
			rawErr, _ := json.Marshal(map[string]any{"type": "error", "code": runErr.Code, "message": runErr.Message, "param": nil})
			_, _ = w.Write(formatSSEFrame(rawErr))
			_ = http.NewResponseController(w).Flush()
		}
	}
	if !stream && response != nil && r.Context().Err() == nil {
		if err := writeJSON(captureJSONResponse(w, p.Recorder, "response"), http.StatusOK, response); err != nil {
			runErr = geminiError(http.StatusBadGateway, "downstream_write_failed", "Could not deliver the Gemini response.")
		}
	}
	s.finishGemini(r.Context(), p, runErr)
}

func (b *geminiBackend) serveWS(s *Server, ctx context.Context, writer *wsFrameWriter, r *http.Request, body map[string]any, raw, rawIn []byte, model string) error {
	p, _, terminal, runErr := b.runGemini(s, ctx, r, body, raw, rawIn, model, "ws", func(frame []byte) error {
		return writer.write(ctx, frame)
	})
	if runErr != nil && !terminal && ctx.Err() == nil {
		_ = writer.writeJSON(ctx, errorFramePayload(runErr))
	}
	s.finishGemini(ctx, p, runErr)
	if runErr != nil {
		return runErr
	}
	return nil
}

func (s *Server) finishGemini(ctx context.Context, p *prepared, err *apiError) {
	outcome := store.OutcomeOK
	var reported error
	if ctx.Err() != nil {
		outcome, reported = store.OutcomeAborted, ctx.Err()
	} else if err != nil {
		outcome, reported = store.OutcomeError, err
	}
	s.finish(context.WithoutCancel(ctx), p, outcome, reported)
}

func (b *geminiBackend) runGemini(s *Server, ctx context.Context, r *http.Request, body map[string]any, raw, rawIn []byte, model, clientProtocol string, emit func([]byte) error) (*prepared, map[string]any, bool, *apiError) {
	key, authErr := s.authenticate(ctx, r)
	if authErr != nil {
		return nil, nil, false, geminiError(401, "invalid_api_key", "Invalid or missing API key.")
	}
	if !gemini.HasModel(model) {
		return nil, nil, false, geminiError(400, "continuation_model_mismatch", "A Gemini parent cannot be used with a different provider.")
	}
	if strings.HasSuffix(r.URL.Path, "/compact") || geminiHasCompaction(body) {
		return nil, nil, false, geminiError(400, "unsupported_operation", "ChatGPT compaction is not available on Gemini.")
	}
	publicModel := stringField(body, "model")
	if publicModel == "" {
		publicModel = model
	}
	var requestBody map[string]any
	wireIn := raw
	if len(rawIn) > 0 {
		wireIn = rawIn
	}
	if err := decodeGeminiJSON(wireIn, &requestBody); err != nil || requestBody == nil {
		return nil, nil, false, geminiError(400, "invalid_gemini_request", "A Gemini request must be a JSON object.")
	}
	if len(rawIn) > 0 {
		delete(requestBody, "type")
	}
	requestBody["model"] = model
	var history []map[string]any
	var pinned int64
	var subject, parentInstructions string
	parentID := stringField(body, "previous_response_id")
	if parentID != "" {
		parent, ok := b.sessions.get(parentID, key.ID)
		if !ok || parent.model != model || decodeGeminiJSON(parent.native, &history) != nil {
			return nil, nil, false, geminiError(400, "previous_response_not_found", "The Gemini parent is unavailable for this key and model. Restart with complete compatible context.")
		}
		pinned, subject, parentInstructions = parent.accountID, parent.subject, parent.instructions
	}
	replay, replayAccount, replaySubject := b.sessions.replay(requestBody["input"], key.ID, model)
	if replayAccount < 0 || (pinned != 0 && replayAccount != 0 && (pinned != replayAccount || subject != replaySubject)) {
		return nil, nil, false, geminiError(400, "continuation_account_mismatch", "Gemini history belongs to different accounts.")
	}
	if pinned == 0 {
		pinned, subject = replayAccount, replaySubject
	}
	persistent, err := gemini.PersistentInstructions(requestBody, parentInstructions)
	if err != nil {
		return nil, nil, false, geminiError(400, "invalid_gemini_request", err.Error())
	}
	native, err := gemini.BuildRequestWithReplay(gemini.WithPreviousInstructions(requestBody, parentInstructions), history, func(item map[string]any) (map[string]any, bool) {
		step, ok := replay[geminiReplayID(item)]
		if !ok {
			return nil, false
		}
		return gemini.NativeReplayStep(geminiReplayID(item), step), true
	})
	if err != nil {
		return nil, nil, false, geminiError(400, "invalid_gemini_request", err.Error())
	}

	p := &prepared{Key: key, ClientBody: body, Transport: "sse", TransportSource: "provider"}
	if s.settings.Get().CaptureEnabled {
		p.Recorder = s.newRecorder(key, nil, clientProtocol, "sse", nil)
		p.Recorder.SetProvider(gemini.ProviderID)
		p.Recorder.OnClientRequest(r.Header, redactGeminiBytes(raw))
		if len(rawIn) > 0 {
			p.Recorder.OnFrame(capture.DirClientIn, "ws_frame", "response.create", redactGeminiBytes(rawIn), nil)
		}
	}
	lease, admitErr := s.admitPreparedKey(ctx, key)
	if admitErr != nil {
		return p, nil, false, admitErr
	}
	p.Release = lease
	account, release, err := b.accounts.Acquire(ctx, key, model, pinned)
	if err != nil {
		return p, nil, false, geminiError(503, "gemini_account_unavailable", "No authorized Gemini AI Ultra account is available for this model and key.")
	}
	p.Account, p.Release = account, composeRelease(lease, release)
	if pinned != 0 && (account.ID != pinned || account.AccountID != subject) {
		return p, nil, false, geminiError(400, "continuation_account_mismatch", "The Gemini parent belongs to a different account.")
	}
	if p.Recorder != nil {
		p.Recorder.SetRoute(account.ID, account.Name, model, "", "sse")
	}
	p.RuleContext = map[string]any{"provider": gemini.ProviderID, "account_id": account.ID, "api_key_id": key.ID,
		"upstream_protocol": "sse", "client_protocol": clientProtocol, "request_method": r.Method, "request_path": path.Clean(r.URL.Path),
		"model": model, "original_model": publicModel}
	engine, version, loadErr := s.ruleService.LoadScope(ctx, gemini.ProviderID)
	if loadErr != nil {
		return p, nil, false, geminiError(500, "rules_unavailable", "Could not load Gemini rules.")
	}
	p.RuleEngine, p.RuleVersion = engine, version
	native, ruleErr := s.applyGeminiRequestRules(ctx, p, native, model)
	if ruleErr != nil {
		return p, nil, false, ruleErr
	}
	payload, err := json.Marshal(native)
	if err != nil {
		return p, nil, false, geminiError(500, "gemini_encode_error", "Could not encode the Gemini request.")
	}
	p.Usage = s.newUsageTracker(key, account, model, clientProtocol, "sse", "", "")
	p.Usage.requestKind = store.RequestKindGeminiSubscription
	if generation, ok := native["generation_config"].(map[string]any); ok {
		p.Usage.reasoningEffort = stringField(generation, "thinking_level")
	}
	s.startUsage(ctx, p.Usage)
	bearer, identity, err := b.accounts.Authorize(ctx, account)
	if err != nil || bearer == "" || identity == "" {
		return p, nil, false, geminiError(503, "gemini_auth_unavailable", "Gemini authorization is unavailable. Check the approved client and reconnect the account if needed.")
	}
	client, err := b.client(account.ProxyURL)
	if err != nil {
		return p, nil, false, geminiError(502, "gemini_transport_error", "Could not initialize the Gemini transport.")
	}
	// Never forward Google credentials to redirected endpoints.
	lockedClient := *client
	lockedClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	upCtx, stop := context.WithCancel(ctx)
	defer stop()
	stopOnShutdown := context.AfterFunc(s.shutdownCtx, stop)
	defer stopOnShutdown()
	var headerTimer *time.Timer
	if timeout := s.cfg.Upstream.RequestTimeoutSeconds; timeout > 0 {
		headerTimer = time.AfterFunc(time.Duration(timeout)*time.Second, stop)
		defer headerTimer.Stop()
	}
	req, err := http.NewRequestWithContext(upCtx, http.MethodPost, b.endpoint, bytes.NewReader(payload))
	if err != nil {
		return p, nil, false, geminiError(500, "gemini_transport_error", "Could not create the Gemini request.")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("User-Agent", identity)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	sink := p.sink()
	observedHeaders := req.Header.Clone()
	observedHeaders.Del("Authorization")
	sink.OnRequestHeaders(b.endpoint, observedHeaders)
	if p.Recorder != nil {
		sink.OnRequestBody(redactGeminiBytes(payload), false)
	}
	resp, err := lockedClient.Do(req)
	if headerTimer != nil {
		headerTimer.Stop()
	}
	if err != nil {
		return p, nil, false, geminiError(502, "gemini_transport_error", "Gemini did not return a response.")
	}
	defer resp.Body.Close()
	sink.OnResponseHeaders(resp.StatusCode, resp.Header)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return p, nil, false, geminiUpstreamError(resp)
	}

	id := geminiResponsePrefix + strings.ReplaceAll(uuid.NewString(), "-", "")
	decoder := gemini.NewDecoder(id, publicModel)
	decoder.FilterEvent = func(event map[string]any) (map[string]any, error) {
		eventType := stringField(event, "event_type")
		if p.Recorder != nil {
			raw, _ := json.Marshal(event)
			p.Recorder.OnFrame("in", store.KindSSEEvent, eventType, redactGeminiBytes(raw), nil)
		}
		if p.RuleEngine == nil {
			return event, nil
		}
		res, err := p.RuleEngine.Apply(ctx, rules.PhaseResponseEvent, &rules.Input{Body: event, Model: model, EventType: eventType, Context: p.RuleContext})
		if err != nil {
			return nil, err
		}
		if out, ok := res.Body.(map[string]any); ok {
			return out, nil
		}
		return nil, geminiError(400, "gemini_rule_error", "Gemini rules must produce a JSON object.")
	}
	terminal := false
	wantsReasoningRef := geminiWantsReasoningRef(body)
	var logicalErr *apiError
	var source io.Reader = resp.Body
	if idle := s.cfg.Upstream.IdleTimeoutSeconds; idle > 0 {
		reader := &geminiIdleReader{Reader: resp.Body, idle: time.Duration(idle) * time.Second}
		reader.timer = time.AfterFunc(reader.idle, stop)
		defer reader.timer.Stop()
		source = reader
	}
	err = decoder.Run(upCtx, source, func(event map[string]any) error {
		typ := stringField(event, "type")
		if wantsReasoningRef {
			addGeminiReasoningRefs(event)
		}
		wire, err := json.Marshal(event)
		if err != nil {
			return err
		}
		p.Usage.noteFrame(typ, time.Now())
		p.Usage.noteUsage(upstream.ExtractUsage(event))
		switch typ {
		case upstream.EventResponseFailed:
			logicalErr = geminiError(502, "gemini_generation_failed", "Gemini reported a failed generation.")
		case upstream.EventResponseIncomplete:
			logicalErr = geminiError(502, "gemini_generation_incomplete", "Gemini returned an incomplete generation.")
		}
		if typ == upstream.EventResponseCompleted && ctx.Err() == nil {
			b.rememberGeminiTurn(decoder, id, native, key, account, model, persistent)
		}
		if e := emit(wire); e != nil {
			if typ == upstream.EventResponseCompleted {
				b.sessions.forget(id)
			}
			return e
		}
		if p.Recorder != nil {
			kind := store.KindSSEEvent
			if clientProtocol == "ws" {
				kind = store.KindWSFrame
			}
			p.Recorder.OnFrame(capture.DirClientOut, kind, typ, wire, nil)
		}
		terminal = upstream.IsTerminal(typ)
		return nil
	})
	response := decoder.Response()
	if err != nil || !terminal {
		if logicalErr != nil && terminal {
			return p, response, true, logicalErr
		}
		return p, nil, terminal, geminiError(502, "gemini_stream_interrupted", "Gemini stream did not deliver a complete terminal event.")
	}
	if logicalErr != nil {
		return p, response, terminal, logicalErr
	}
	if wantsReasoningRef && response != nil {
		addGeminiReasoningRefs(map[string]any{"response": response})
	}
	return p, response, terminal, nil
}

func asGeminiSteps(v any) ([]map[string]any, error) {
	if steps, ok := v.([]map[string]any); ok {
		return steps, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var steps []map[string]any
	err = decodeGeminiJSON(raw, &steps)
	return steps, err
}

func geminiHasCompaction(body map[string]any) bool {
	compact, err := detectCompaction(body, false)
	return err != nil || compact
}

func geminiUpstreamError(resp *http.Response) *apiError {
	// Google sends both flat and Google RPC envelopes. Use text only to
	// classify a response; do not return arbitrary upstream payloads.
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	msg := strings.ToLower(string(raw))
	status := resp.StatusCode
	wait, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
	var out *apiError
	switch {
	case (status == 400 || status == 429) && (strings.Contains(msg, "limit: 0") || strings.Contains(msg, "not supported for per-user quota")):
		out = geminiError(429, "gemini_model_not_on_plan", "This model is not available on the AI Ultra plan.")
	case status == 429 && (strings.Contains(msg, "allowance") || strings.Contains(msg, "per month") || strings.Contains(msg, "per day") || wait >= 300):
		out = geminiError(429, "gemini_allowance_exhausted", "The AI Ultra plan allowance is exhausted.")
	case status == 429:
		out = geminiError(429, "gemini_rate_limited", "Gemini temporarily rate-limited this request.")
	case status == 401 || (status == 403 && (strings.Contains(msg, "access_token_scope_insufficient") || strings.Contains(msg, "insufficient authentication scope"))):
		out = geminiError(status, "gemini_reauthorization_required", "Reconnect the Gemini account to restore authorization.")
	case status == 403 && (strings.Contains(msg, "service_disabled") || strings.Contains(msg, "oauth client is not authorized")):
		out = geminiError(403, "gemini_client_not_approved", "The configured OAuth client is not enabled for AI Ultra.")
	case status == 402 || status == 403:
		out = geminiError(status, "gemini_plan_access_denied", "This account does not have access to the Google AI Ultra plan.")
	case status == 400:
		out = geminiError(400, "gemini_request_rejected", "Google rejected the Gemini request.")
	default:
		out = geminiError(502, "gemini_upstream_error", "Gemini could not complete the request.")
	}
	out.ResponseHeaders = safeRetryHeaders(resp.Header)
	return out
}

func redactGeminiBytes(raw []byte) []byte {
	var value any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&value) != nil {
		return nil
	}
	var redact func(any)
	redact = func(v any) {
		switch item := v.(type) {
		case map[string]any:
			for k, child := range item {
				if k == "signature" || k == "thought_signature" || k == "encrypted_content" {
					item[k] = "[redacted]"
				} else {
					redact(child)
				}
			}
		case []any:
			for _, child := range item {
				redact(child)
			}
		}
	}
	redact(value)
	b, _ := json.Marshal(value)
	return b
}

func (s *Server) applyGeminiRequestRules(ctx context.Context, p *prepared, native map[string]any, model string) (map[string]any, *apiError) {
	if p.RuleEngine == nil {
		return native, nil
	}
	res, err := p.RuleEngine.Apply(ctx, rules.PhaseRequest, &rules.Input{Body: native, Model: model, Context: p.RuleContext})
	if err != nil {
		return nil, geminiError(400, "gemini_rule_error", "A Gemini rule could not be applied.")
	}
	if res.Blocked {
		return nil, geminiError(res.Status, "blocked_by_rule", res.Reason)
	}
	if p.Recorder != nil {
		p.recordRuleResult(res, "", "", nil)
	}
	shaped, ok := res.Body.(map[string]any)
	if !ok {
		return nil, geminiError(400, "gemini_rule_error", "Gemini rules must produce a JSON object.")
	}
	// Protocol and replay items stay authoritative after configurable options.
	for _, k := range []string{"model", "store", "stream", "input"} {
		shaped[k] = native[k]
	}
	if generation, ok := shaped["generation_config"].(map[string]any); ok {
		if level := stringField(generation, "thinking_level"); level != "" {
			if !gemini.SupportedThinkingLevel(model, level) {
				return nil, geminiError(400, "gemini_rule_option_unsupported", "A rule selected a thinking level this Gemini model does not support.")
			}
		}
	}
	return shaped, nil
}

func (b *geminiBackend) visibleModels(ctx context.Context, key *store.APIKey) ([]store.CatalogModel, error) {
	var out []store.CatalogModel
	accounts, err := b.accounts.Eligible(ctx, key)
	if err != nil {
		return nil, err
	}
	for _, model := range gemini.Catalog() {
		for _, account := range accounts {
			if !geminiModelAllowed(account, model.ID) {
				continue
			}
			levels := make([]map[string]string, 0, len(model.ThinkingLevels))
			for _, level := range model.ThinkingLevels {
				levels = append(levels, map[string]string{"effort": level, "description": level})
			}
			data := map[string]any{"owned_by": "google", "provider": gemini.ProviderID, "supported_reasoning_levels": levels, "supports_reasoning_summary_parameter": true,
				"input_modalities": []string{"text", "image"}, "context_window": model.ContextWindow, "max_output_tokens": model.MaxOutputTokens}
			metadata := make(map[string]json.RawMessage, len(data))
			for k, v := range data {
				metadata[k], _ = json.Marshal(v)
			}
			out = append(out, store.CatalogModel{ID: model.ID, Name: model.Name, Source: gemini.ProviderID, Metadata: metadata})
			break
		}
	}
	return out, nil
}

func geminiModelAllowed(account *store.Account, model string) bool {
	for _, m := range account.DisabledModels {
		if m == model {
			return false
		}
	}
	for _, rule := range account.InheritedModelRestrictions {
		if rule.Model == model {
			return false
		}
	}
	return true
}

const geminiReasoningRefPrefix = "pi-gemini-replay:"

func geminiReplayID(item map[string]any) string {
	if id := stringField(item, "id"); id != "" {
		return id
	}
	val := stringField(item, "encrypted_content")
	// It is an opaque lookup token, not a signature supplied by the client.
	if len(val) > 200 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(val)
	if err != nil {
		return ""
	}
	id, ok := strings.CutPrefix(string(raw), geminiReasoningRefPrefix)
	if ok {
		return id
	}
	return ""
}

func geminiWantsReasoningRef(body map[string]any) bool {
	values, _ := body["include"].([]any)
	for _, v := range values {
		if v == "reasoning.encrypted_content" {
			return true
		}
	}
	return false
}

func addGeminiReasoningRefs(event map[string]any) {
	add := func(item map[string]any) {
		id := stringField(item, "id")
		if stringField(item, "type") == "reasoning" && id != "" {
			item["encrypted_content"] = base64.RawURLEncoding.EncodeToString([]byte(geminiReasoningRefPrefix + id))
		}
	}
	if item, ok := event["item"].(map[string]any); ok {
		add(item)
	}
	if r, ok := event["response"].(map[string]any); ok {
		switch out := r["output"].(type) {
		case []map[string]any:
			for _, item := range out {
				add(item)
			}
		case []any:
			for _, entry := range out {
				if item, ok := entry.(map[string]any); ok {
					add(item)
				}
			}
		}
	}
}

func (b *geminiBackend) rememberGeminiTurn(decoder *gemini.Decoder, id string, native map[string]any, key *store.APIKey, account *store.Account, model, persistent string) {
	response := decoder.Response()
	if stringField(response, "status") != "completed" {
		return
	}
	steps := decoder.OutputSteps()
	input, err := asGeminiSteps(native["input"])
	if err != nil {
		return
	}
	outputIDs := geminiOutputIndex(response["output"], len(input), len(steps))
	b.sessions.put(id, geminiSession{keyID: key.ID, accountID: account.ID, subject: account.AccountID, model: model, instructions: persistent, outputIDs: outputIDs}, append(input, steps...))
}

func decodeGeminiJSON(raw []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return d.Decode(out)
}

type geminiIdleReader struct {
	io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (r *geminiIdleReader) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	if n > 0 && err == nil {
		r.timer.Reset(r.idle)
	}
	return n, err
}
