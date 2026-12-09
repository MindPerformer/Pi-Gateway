package admin

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"pi-gateway/internal/provideraccounts"
	"pi-gateway/internal/providers/gemini"
	"pi-gateway/internal/store"
)

func (s *Server) providerAccountRoutes(mux *http.ServeMux) {
	for pattern, handle := range map[string]http.HandlerFunc{
		"GET /api/providers/gemini/settings":                 s.handleGeminiSettings,
		"PUT /api/providers/gemini/settings":                 s.handleGeminiSettings,
		"POST /api/providers/gemini/oauth/start":             s.handleStartGemini,
		"POST /api/providers/gemini/oauth/{flowID}/complete": s.handleCompleteGemini,
		"PATCH /api/providers/gemini/accounts/{id}":          s.handleGeminiAccount,
		"DELETE /api/providers/gemini/accounts/{id}":         s.handleGeminiAccount,
	} {
		mux.HandleFunc(pattern, s.requireAuth(handle))
	}
}
func providerErr(w http.ResponseWriter, err error) {
	var grantErr *provideraccounts.GrantError
	switch {
	case errors.Is(err, provideraccounts.ErrNoFlow):
		writeErr(w, 404, err.Error())
	case errors.Is(err, provideraccounts.ErrFlowLimit):
		writeErr(w, 429, err.Error())
	case errors.Is(err, gemini.ErrOAuthUnconfigured):
		writeErr(w, 409, gemini.ErrOAuthUnconfigured.Error())
	case errors.Is(err, provideraccounts.ErrInvalidAccount), errors.Is(err, provideraccounts.ErrInvalidSettings):
		writeErr(w, 400, err.Error())
	case errors.As(err, &grantErr):
		writeErr(w, 400, grantErr.Error())
	default:
		writeErr(w, 500, "could not complete the Gemini account operation")
	}
}
func (s *Server) handleGeminiSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var conf provideraccounts.Settings
	var err error
	if r.Method == http.MethodPut {
		var input provideraccounts.SettingsUpdate
		if decodeProviderJSON(r, &input) != nil {
			writeErr(w, 400, "invalid Gemini settings")
			return
		}
		conf, err = s.geminiAccounts.UpdateSettings(r.Context(), input)
		if err == nil {
			_ = s.store.RecordAudit(r.Context(), "provider.gemini.settings", "Gemini OAuth configuration updated")
		}
	} else {
		conf, err = s.geminiAccounts.Settings(r.Context())
	}
	if err != nil {
		providerErr(w, err)
		return
	}
	writeJSON(w, 200, conf)
}
func (s *Server) handleStartGemini(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	var input provideraccounts.StartOptions
	if decodeProviderJSON(r, &input) != nil {
		writeErr(w, 400, "invalid Gemini account selection")
		return
	}
	info, err := s.geminiAccounts.Start(r.Context(), sessionToken(r), input)
	if err != nil {
		providerErr(w, err)
		return
	}
	writeJSON(w, 200, info)
}
func (s *Server) handleCompleteGemini(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var input struct {
		RedirectURL string `json:"redirectUrl"`
	}
	if decodeProviderJSON(r, &input) != nil {
		writeErr(w, 400, "invalid callback")
		return
	}
	a, err := s.geminiAccounts.Complete(r.Context(), sessionToken(r), r.PathValue("flowID"), input.RedirectURL)
	if err != nil {
		providerErr(w, err)
		return
	}
	if a == nil {
		writeErr(w, 404, accountNotFoundMessage)
		return
	}
	_ = s.store.RecordAudit(r.Context(), "provider.gemini.authorized", a.Name)
	writeJSON(w, 200, map[string]any{"account": s.viewAccount(r.Context(), a)})
}
func (s *Server) handleGeminiAccount(w http.ResponseWriter, r *http.Request) {
	id, err := pathInt(r, "id")
	if err != nil {
		writeErr(w, 400, "invalid account ID")
		return
	}
	a, err := s.store.GetProviderAccount(r.Context(), store.GeminiProvider, id)
	if err != nil {
		providerErr(w, err)
		return
	}
	if a == nil {
		writeErr(w, 404, accountNotFoundMessage)
		return
	}
	if r.Method == http.MethodDelete {
		if err = s.store.DeleteGeminiAccount(r.Context(), id); err != nil {
			providerErr(w, err)
			return
		}
		_ = s.store.RecordAudit(r.Context(), "provider.gemini.deleted", a.Name)
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	var in struct {
		Name           *string         `json:"name"`
		Enabled        *bool           `json:"enabled"`
		GroupIDs       []int64         `json:"groupIds"`
		ProxyID        json.RawMessage `json:"proxyId"`
		DisabledModels []string        `json:"disabledModels"`
	}
	if decodeProviderJSON(r, &in) != nil {
		writeErr(w, 400, "invalid Gemini account fields")
		return
	}
	if (in.Name != nil && len(*in.Name) > 200) || len(in.GroupIDs) > 100 {
		writeErr(w, 400, "invalid name or group count")
		return
	}
	for _, id := range in.GroupIDs {
		if id <= 0 {
			writeErr(w, 400, "invalid account group ID")
			return
		}
	}
	for _, id := range in.DisabledModels {
		if !gemini.HasModel(id) {
			writeErr(w, 400, "unknown Gemini model")
			return
		}
	}
	patch := store.AccountManagementPatch{Name: in.Name, Enabled: in.Enabled, GroupIDs: in.GroupIDs, DisabledModels: in.DisabledModels}
	if len(in.ProxyID) > 0 {
		selected, err := s.resolveProxySelection(r.Context(), in.ProxyID)
		if err != nil {
			writeErr(w, 400, "invalid proxy selection")
			return
		}
		patch.Proxy = &store.AccountProxyPatch{}
		if selected != nil {
			patch.Proxy.ID = &selected.ID
			patch.Proxy.URL = selected.URL
		}
	}
	if err = s.store.PatchGeminiAccount(r.Context(), id, patch); err != nil {
		writePolicyError(w, err)
		return
	}
	a, err = s.store.GetProviderAccount(r.Context(), store.GeminiProvider, id)
	if err != nil {
		providerErr(w, err)
		return
	}
	if a == nil {
		writeErr(w, 404, accountNotFoundMessage)
		return
	}
	_ = s.store.RecordAudit(r.Context(), "provider.gemini.updated", a.Name)
	writeJSON(w, 200, map[string]any{"account": s.viewAccount(r.Context(), a)})
}

// New provider endpoints reject fields from the wrong protocol rather than
// silently acknowledging an unrelated operation. Never reflect input on error.
func decodeProviderJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if e := dec.Decode(v); e != nil {
		return e
	}
	if e := dec.Decode(new(json.RawMessage)); e != io.EOF {
		return errors.New("unexpected trailing data")
	}
	return nil
}
