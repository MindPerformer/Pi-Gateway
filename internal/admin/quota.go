package admin

import (
	"context"
	"errors"
	"net/http"
	"time"

	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"
)

// quotaView is the account quota state as the UI consumes it.
type quotaView struct {
	// Cost is all retained account usage; window costs align with the quota report.
	Cost        *store.UsageCost  `json:"cost"`
	WindowCosts []quotaWindowCost `json:"window_costs"`
	// Report is the parsed usage: rate-limit windows, credits, spend control.
	Report *quota.Report `json:"report"`
	// ResetCredits is the inventory of consumable rate-limit resets.
	ResetCredits *quota.ResetCredits `json:"reset_credits"`
	// Windows is a flattened convenience list ordered for display.
	Windows []quota.Window `json:"windows"`
	// Session is the 5-hour window of the primary ("codex") bucket, if reported.
	Session *quota.Window `json:"session"`
	// Weekly is the 7-day window of the primary bucket, if reported.
	Weekly *quota.Window `json:"weekly"`
	// UpdatedAt is when the snapshot was fetched (unix ms).
	UpdatedAt int64 `json:"updated_at"`
	// Error explains why the snapshot may be stale.
	Error string `json:"error,omitempty"`
	// Available reports whether a quota client is configured at all.
	Available bool `json:"available"`
}

type quotaWindowCost struct {
	LimitID                   string                `json:"limit_id"`
	Role                      string                `json:"role"`
	StartAt                   int64                 `json:"start_at"`
	AsOf                      int64                 `json:"as_of"`
	Usage                     *store.UsageCost      `json:"usage"`
	EstimatedTotalUSD         *float64              `json:"estimated_total_usd"`
	EstimatedRemainingUSD     *float64              `json:"estimated_remaining_usd"`
	EstimatedBaseTotalUSD     *float64              `json:"estimated_base_total_usd,omitempty"`
	EstimatedBaseRemainingUSD *float64              `json:"estimated_base_remaining_usd,omitempty"`
	EstimateMinimum           *quotaEstimateMinimum `json:"estimate_minimum,omitempty"`
	EstimateSource            string                `json:"estimate_source,omitempty"`
	EstimateMethod            string                `json:"estimate_method,omitempty"`
	PreviousAt                int64                 `json:"previous_at,omitempty"`
	UnavailableReason         string                `json:"unavailable_reason,omitempty"`
	// Partial marks a display-only ratio from recorded spend and the current share.
	Partial bool `json:"partial"`
	Unknown bool `json:"unknown"`
}

// A lower bound on the API-equivalent value, not a calibrated point estimate.
type quotaEstimateMinimum struct {
	TotalUSD         float64 `json:"total_usd"`
	RemainingUSD     float64 `json:"remaining_usd"`
	BaseTotalUSD     float64 `json:"base_total_usd"`
	BaseRemainingUSD float64 `json:"base_remaining_usd"`
}

func (s *Server) buildQuotaView(ctx context.Context, account *store.Account) quotaView {
	if account == nil {
		return s.calculateQuotaView(ctx, nil)
	}
	return s.cachedQuotaView(ctx, account)
}

func (s *Server) calculateQuotaView(ctx context.Context, account *store.Account) quotaView {
	view := quotaView{
		Windows:     []quota.Window{},
		WindowCosts: []quotaWindowCost{},
		Available:   s.accounts.QuotaClient() != nil,
	}
	if account != nil {
		view.Cost = s.quotaAccountCost(ctx, account.ID)
	}
	// Quota state is produced by the Codex credential; without one there is no
	// authoritative snapshot to show, so no account-facing response may expose a
	// stale cached value.
	if account == nil || !account.CodexLinked() {
		return view
	}
	view.UpdatedAt = account.QuotaUpdatedAt
	view.Error = account.QuotaError
	snapshot := s.accounts.QuotaSnapshot(account)
	if snapshot == nil {
		return view
	}
	view.Report = snapshot.Report
	view.ResetCredits = snapshot.ResetCredits
	if snapshot.Report != nil {
		view.Windows = snapshot.Report.Windows
		view.Session = quota.FindWindow(snapshot.Report.Windows, "codex", quota.KindShortTerm)
		view.Weekly = quota.FindWindow(snapshot.Report.Windows, "codex", quota.KindWeekly)
		// Legacy reports may lack fetched_at. A failed refresh updates the account
		// timestamp without updating the report, so it cannot be used in that case.
		asOf := quotaSnapshotTime(account, snapshot.Report)
		for _, window := range view.Windows {
			// Additional buckets do not identify which model requests consumed them.
			if window.LimitID == "codex" {
				cost := s.buildQuotaWindowCostForReport(ctx, account.ID, window, snapshot.Report, asOf, store.NowMS(), account.CodexRefreshToken)
				view.WindowCosts = append(view.WindowCosts, cost)
			}
		}
	}
	return view
}

func (s *Server) quotaAccountCost(ctx context.Context, accountID int64) *store.UsageCost {
	if data, ok := ctx.Value(quotaQueryContextKey{}).(*quotaQueryData); ok {
		if data.err != nil {
			return nil
		}
		cost := data.usage.Cost
		return &cost
	}
	cost, _ := s.store.AccountUsageCost(ctx, accountID, store.UsageRange{}, 0)
	return cost
}

func (s *Server) buildQuotaWindowCost(ctx context.Context, accountID int64, window quota.Window, asOf, now int64) quotaWindowCost {
	return s.buildQuotaWindowCostForReport(ctx, accountID, window, nil, asOf, now)
}

// handleGetQuota returns the stored snapshot without contacting the upstream.
func (s *Server) handleGetQuota(w http.ResponseWriter, r *http.Request) {
	id, err := pathInt(r, "id")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	account, err := s.store.GetAccount(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if account == nil {
		writeErr(w, http.StatusNotFound, accountNotFoundMessage)
		return
	}
	// The snapshot is produced by the Codex credential; without one there is
	// nothing authoritative to show, so surface the same conflict as refresh.
	if !account.CodexLinked() {
		writeErr(w, http.StatusConflict, codexCredentialRequiredMessage)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"quota": s.buildQuotaView(r.Context(), account)})
}

// handleRefreshQuota fetches fresh quota data from the upstream and returns it.
func (s *Server) handleRefreshQuota(w http.ResponseWriter, r *http.Request) {
	id, err := pathInt(r, "id")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	account, err := s.store.GetAccount(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if account == nil {
		writeErr(w, http.StatusNotFound, accountNotFoundMessage)
		return
	}
	if s.accounts.QuotaClient() == nil {
		writeErr(w, http.StatusServiceUnavailable, "quota fetching is not configured")
		return
	}
	// Quota state lives on the Codex backend, so it needs the account's optional
	// Codex credential rather than the ChatGPT model credential.
	if !account.CodexLinked() {
		writeErr(w, http.StatusConflict, codexCredentialRequiredMessage)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()

	snapshot, refreshErr := s.accounts.RefreshQuota(ctx, account)
	updated, err := s.store.GetAccount(r.Context(), id)
	if err != nil || updated == nil {
		updated = account
	}

	view := s.buildQuotaView(r.Context(), updated)
	writeJSON(w, http.StatusOK, map[string]any{
		"quota":   view,
		"fetched": snapshot != nil,
		"error":   errorString(refreshErr),
	})
}

// handleConsumeResetCredit spends one rate-limit reset credit for an account.
//
// This is the manual "use a reset" action: it immediately restores the exhausted
// window, so the response carries the refreshed quota.
func (s *Server) handleConsumeResetCredit(w http.ResponseWriter, r *http.Request) {
	id, err := pathInt(r, "id")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	account, err := s.store.GetAccount(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if account == nil {
		writeErr(w, http.StatusNotFound, accountNotFoundMessage)
		return
	}
	if s.accounts.QuotaClient() == nil {
		writeErr(w, http.StatusServiceUnavailable, "quota fetching is not configured")
		return
	}
	// Quota state lives on the Codex backend, so it needs the account's optional
	// Codex credential rather than the ChatGPT model credential.
	if !account.CodexLinked() {
		writeErr(w, http.StatusConflict, codexCredentialRequiredMessage)
		return
	}

	var body struct {
		CreditID string `json:"credit_id"`
	}
	_ = decodeJSON(r, &body)

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	result, snapshot, err := s.accounts.ConsumeResetCredit(ctx, account, body.CreditID)

	updated, getErr := s.store.GetAccount(r.Context(), id)
	if getErr != nil || updated == nil {
		updated = account
	}
	view := s.buildQuotaView(r.Context(), updated)

	status := http.StatusOK
	if err != nil {
		status = http.StatusBadGateway
		var consumeErr *quota.ConsumeError
		switch {
		case errors.As(err, &consumeErr):
			// A business refusal is a client-visible decision, not a gateway fault.
			status = http.StatusConflict
			if consumeErr.Code == quota.CodeNoCredit || consumeErr.Code == quota.CodeNothingToReset {
				status = http.StatusConflict
			}
		}
	}

	payload := map[string]any{
		"quota":   view,
		"fetched": snapshot != nil,
		"error":   errorString(err),
	}
	if result != nil {
		payload["result"] = result
	}
	if err == nil && result != nil {
		_ = s.store.RecordAudit(r.Context(), "account.reset_credit_consumed", account.Name+" ("+result.Code+")")
	}
	writeJSON(w, status, payload)
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
