package admin

import (
	"context"
	"errors"
	"time"

	"pi-gateway/internal/pricing"
	"pi-gateway/internal/quota"
	"pi-gateway/internal/store"
)

type quotaQueryContextKey struct{}
type quotaHistoryKey struct {
	accountID     int64
	limitID, role string
}
type quotaReadingKey struct {
	quotaHistoryKey
	since, until int64
}
type quotaReadingsResult struct {
	values []store.QuotaReading
	err    error
}
type quotaEstimateResult struct {
	value *store.QuotaEstimate
	err   error
}

type quotaQueryData struct {
	usage       *store.AccountUsageSnapshot
	err         error
	readings    map[quotaReadingKey]quotaReadingsResult
	estimates   map[quotaHistoryKey]quotaEstimateResult
	saveSkipped bool
}

func (s *Server) prepareQuotaQuery(ctx context.Context, account *store.Account) (context.Context, *quotaQueryData) {
	data := &quotaQueryData{readings: map[quotaReadingKey]quotaReadingsResult{}, estimates: map[quotaHistoryKey]quotaEstimateResult{}}
	var price func(store.UsageRecord) (int64, int64, bool)
	var key store.AccountUsageSnapshotKey
	if s.pricing != nil {
		key.Prices = s.pricing.Snapshot().ValuationKey()
	}
	var since int64
	if account.CodexLinked() {
		if snapshot := s.accounts.QuotaSnapshot(account); snapshot != nil && snapshot.Report != nil {
			asOf := quotaSnapshotTime(account, snapshot.Report)
			since = quotaUsageSince(snapshot.Report, asOf)
			quotaPrices := s.quotaPriceSnapshot()
			key.QuotaPrices = quotaPrices.ValuationKey()
			price = newQuotaRecordPricer(quotaPrices)
		}
	}
	currentKey := func() store.AccountUsageSnapshotKey {
		var current store.AccountUsageSnapshotKey
		if s.pricing != nil {
			current.Prices = s.pricing.Snapshot().ValuationKey()
		}
		if price != nil {
			current.QuotaPrices = s.quotaPriceSnapshot().ValuationKey()
		}
		return current
	}
	data.usage, data.err = s.store.LoadCachedAccountUsageSnapshot(ctx, account.ID, since, key, price, currentKey)
	return context.WithValue(ctx, quotaQueryContextKey{}, data), data
}

func quotaUsageSince(report *quota.Report, asOf int64) int64 {
	since := asOf - quotaSpendHistory
	for _, window := range report.Windows {
		if window.LimitID == "codex" && window.WindowSeconds > 0 && window.WindowSeconds <= window.ResetAt/1000 {
			since = min(since, window.ResetAt-window.WindowSeconds*1000)
		}
	}
	return since
}

func quotaSnapshotTime(account *store.Account, report *quota.Report) int64 {
	asOf := report.FetchedAt
	if asOf == 0 && account.QuotaError == "" && report.Error == "" {
		asOf = account.QuotaUpdatedAt
	}
	return asOf
}

func newQuotaRecordPricer(snapshot *pricing.Snapshot) func(store.UsageRecord) (int64, int64, bool) {
	type key struct {
		model, tier string
		factor      float64
	}
	type selectedPrice struct {
		calculator *pricing.CostCalculator
		known      bool
	}
	prices := map[key]selectedPrice{}
	return func(r store.UsageRecord) (int64, int64, bool) {
		if r.InputTokens == nil || r.OutputTokens == nil {
			return 0, 0, false
		}
		tier, _ := pricing.BilledTierFromDetails(r.RequestedServiceTier, r.ServiceTier, r.BillingDetails)
		at := time.UnixMilli(r.StartedAt)
		k := key{r.Model, tier, snapshot.PriceTimeFactor(r.Model, tier, at)}
		selected, found := prices[k]
		if !found {
			selected.calculator, selected.known = snapshot.SubscriptionCalculator(r.Model, tier, at)
			prices[k] = selected
		}
		if !selected.known {
			return 0, 0, false
		}
		var cached, write int64
		if r.CachedTokens != nil {
			cached = *r.CachedTokens
		}
		if r.CacheWriteTokens != nil {
			write = *r.CacheWriteTokens
		}
		cost, base, costOK, baseOK := selected.calculator.CostAndBase(*r.InputTokens, cached, write, *r.OutputTokens)
		if !costOK {
			return 0, 0, false
		}
		return cost, base, baseOK
	}
}

func (s *Server) quotaUsage(ctx context.Context, accountID int64, interval store.UsageRange, settledBefore int64,
	visit func(store.QuotaUsageCall)) (*store.QuotaUsageCost, error) {
	if data, ok := ctx.Value(quotaQueryContextKey{}).(*quotaQueryData); ok {
		if data.err != nil {
			return nil, data.err
		}
		return data.usage.QuotaUsage(interval, settledBefore, visit), nil
	}
	return s.store.AccountQuotaCalls(ctx, accountID, interval, settledBefore, newQuotaRecordPricer(s.quotaPriceSnapshot()), visit)
}

func (s *Server) quotaReadings(ctx context.Context, accountID int64, limitID, role string, since, until int64) ([]store.QuotaReading, error) {
	data, ok := ctx.Value(quotaQueryContextKey{}).(*quotaQueryData)
	if !ok {
		return s.store.QuotaReadings(ctx, accountID, limitID, role, since, until)
	}
	key := quotaReadingKey{quotaHistoryKey{accountID, limitID, role}, since, until}
	result, found := data.readings[key]
	if !found {
		result.values, result.err = s.store.QuotaReadings(ctx, accountID, limitID, role, since, until)
		data.readings[key] = result
	}
	// The credit/delta calculations append and sort their own readings.
	return append([]store.QuotaReading(nil), result.values...), result.err
}

func (s *Server) quotaEstimate(ctx context.Context, accountID int64, limitID, role string) (*store.QuotaEstimate, error) {
	data, ok := ctx.Value(quotaQueryContextKey{}).(*quotaQueryData)
	if !ok {
		return s.store.GetQuotaEstimate(ctx, accountID, limitID, role)
	}
	key := quotaHistoryKey{accountID, limitID, role}
	result, found := data.estimates[key]
	if !found {
		result.value, result.err = s.store.GetQuotaEstimate(ctx, accountID, limitID, role)
		data.estimates[key] = result
	}
	return result.value, result.err
}

func (s *Server) persistQuotaEstimate(ctx context.Context, estimate *store.QuotaEstimate) {
	previous, err := s.quotaEstimate(ctx, estimate.AccountID, estimate.LimitID, estimate.Role)
	if err == nil && quotaEstimateUnchanged(previous, estimate) {
		return
	}
	if err == nil {
		err = s.store.TrySaveQuotaEstimate(ctx, estimate)
	}
	if data, ok := ctx.Value(quotaQueryContextKey{}).(*quotaQueryData); ok {
		if err != nil {
			data.saveSkipped = true
		} else {
			data.estimates[quotaHistoryKey{estimate.AccountID, estimate.LimitID, estimate.Role}] = quotaEstimateResult{value: estimate}
		}
	}
	if err == nil || s.logger == nil {
		return
	}
	if errors.Is(err, store.ErrQuotaEstimateBusy) {
		s.logger.Debug("quota estimate persistence deferred", "account_id", estimate.AccountID, "reason", "account_busy")
	} else {
		s.logger.Warn("saving quota estimate", "account_id", estimate.AccountID, "error", err)
	}
}

func quotaEstimateUnchanged(previous, next *store.QuotaEstimate) bool {
	return previous != nil && (previous.AsOf > next.AsOf || previous.AsOf == next.AsOf &&
		previous.StartAt == next.StartAt && previous.ResetAt == next.ResetAt && previous.UsedPercent == next.UsedPercent &&
		previous.TotalUSD == next.TotalUSD && previous.BaseTotalUSD == next.BaseTotalUSD)
}
