package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

const QuotaEstimateSchemaSQL = `
CREATE TABLE IF NOT EXISTS quota_estimates (
 account_id INTEGER NOT NULL,
 limit_id TEXT NOT NULL,
 role TEXT NOT NULL,
 start_at INTEGER NOT NULL,
 reset_at INTEGER NOT NULL,
 as_of INTEGER NOT NULL,
 used_percent REAL NOT NULL,
 total_usd REAL NOT NULL,
 base_total_usd REAL NOT NULL,
 PRIMARY KEY(account_id,limit_id,role)
);
`

type QuotaEstimate struct {
	AccountID                           int64
	LimitID, Role                       string
	StartAt, ResetAt, AsOf              int64
	UsedPercent, TotalUSD, BaseTotalUSD float64
	ExpectedRefreshToken                string `json:"-"`
}

type QuotaUsageCost struct {
	Usage            UsageCost
	BaseCostMicros   int64
	FirstOwnAt       int64
	LastSuccessfulAt int64
}

func (s *Store) AccountQuotaUsage(ctx context.Context, accountID int64, interval UsageRange, settledBefore int64,
	price func(UsageRecord) (costMicros, baseCostMicros int64, ok bool)) (*QuotaUsageCost, error) {
	if accountID <= 0 || price == nil {
		return nil, errors.New("store: quota usage requires account and pricing")
	}
	var out QuotaUsageCost
	// Magpie checks when the gateway's own retained log begins, not when this
	// particular account first happened to receive a request in the window.
	if err := s.QueryRowContext(ctx, `SELECT coalesce(min(started_at),0) FROM usage_records WHERE outcome<>'running'`).Scan(&out.FirstOwnAt); err != nil {
		return nil, err
	}
	where, args := usageWhere(UsageFilter{UsageRange: interval, AccountID: accountID})
	where += settledConsumption + ` AND NOT (outcome='failed' AND (upstream_send_state='not_sent' OR status_code>=400))`
	if settledBefore > 0 {
		where += ` AND completed_at<=?`
		args = append(args, settledBefore)
	}
	err := s.walkUsageValuations(ctx, where, args, func(r UsageRecord) {
		if r.Outcome == "succeeded" && r.StartedAt > out.LastSuccessfulAt {
			out.LastSuccessfulAt = r.StartedAt
		}
		if r.InputTokens != nil && r.OutputTokens != nil {
			input := *r.InputTokens
			if r.CachedTokens != nil {
				input -= *r.CachedTokens
			}
			if r.CacheWriteTokens != nil {
				input -= *r.CacheWriteTokens
			}
			if input <= 0 && *r.OutputTokens <= 0 {
				return
			}
		}
		cost, base, ok := price(r)
		if !ok {
			out.Usage.UnpricedRequests++
			return
		}
		out.Usage.PricedRequests++
		out.Usage.CostMicros += cost
		out.BaseCostMicros += base
		out.Usage.BaseCostMicros += base
	})
	return &out, err
}

func (s *Store) GetQuotaEstimate(ctx context.Context, accountID int64, limitID, role string) (*QuotaEstimate, error) {
	r := &QuotaEstimate{AccountID: accountID, LimitID: limitID, Role: role}
	err := s.QueryRowContext(ctx, `SELECT start_at,reset_at,as_of,used_percent,total_usd,base_total_usd FROM quota_estimates WHERE account_id=? AND limit_id=? AND role=?`, accountID, limitID, role).
		Scan(&r.StartAt, &r.ResetAt, &r.AsOf, &r.UsedPercent, &r.TotalUSD, &r.BaseTotalUSD)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

var ErrQuotaEstimateBusy = errors.New("store: quota estimate account is busy")

func (s *Store) SaveQuotaEstimate(ctx context.Context, r *QuotaEstimate) error {
	return s.saveQuotaEstimate(ctx, r, false)
}

// TrySaveQuotaEstimate keeps an opportunistic display calculation from waiting
// behind a PostgreSQL account writer. The caller may still show its calculated
// value and try persistence on a later read.
func (s *Store) TrySaveQuotaEstimate(ctx context.Context, r *QuotaEstimate) error {
	err := s.saveQuotaEstimate(ctx, r, true)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return ErrQuotaEstimateBusy
	}
	return err
}

func (s *Store) saveQuotaEstimate(ctx context.Context, r *QuotaEstimate, noWait bool) error {
	if r == nil || r.AccountID <= 0 {
		return errors.New("store: invalid quota estimate")
	}
	return s.withTransaction(ctx, nil, func(tx *storeTx) error {
		if r.ExpectedRefreshToken != "" {
			// Hold the same account lock as unlink/relink until the estimate
			// commits; a predicate-only INSERT can race a concurrent clear.
			refreshToken, err := lockQuotaEstimateAccount(ctx, tx, r.AccountID, noWait)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if refreshToken != r.ExpectedRefreshToken {
				return nil
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO quota_estimates(account_id,limit_id,role,start_at,reset_at,as_of,used_percent,total_usd,base_total_usd)
 VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(account_id,limit_id,role) DO UPDATE SET start_at=excluded.start_at,reset_at=excluded.reset_at,
 as_of=excluded.as_of,used_percent=excluded.used_percent,total_usd=excluded.total_usd,base_total_usd=excluded.base_total_usd
 WHERE excluded.as_of>=quota_estimates.as_of`, r.AccountID, r.LimitID, r.Role, r.StartAt, r.ResetAt, r.AsOf, r.UsedPercent, r.TotalUSD, r.BaseTotalUSD)
		if err != nil {
			return err
		}
		return tx.Commit()
	})
}

func lockQuotaEstimateAccount(ctx context.Context, tx *storeTx, accountID int64, noWait bool) (string, error) {
	if noWait && tx.store.driver == "postgres" {
		var refresh string
		err := tx.QueryRowContext(ctx, `SELECT codex_refresh_token FROM accounts WHERE id=? FOR UPDATE NOWAIT`, accountID).Scan(&refresh)
		return refresh, err
	}
	account, err := lockModelCatalogAccount(ctx, tx, accountID)
	if err != nil {
		return "", err
	}
	return account.CodexRefreshToken, nil
}

// An account row can be relinked to a different subscription. Do not carry a
// previous identity's quota readings or estimate across that boundary.
func (tx *storeTx) clearQuotaHistory(ctx context.Context, accountID int64) error {
	for _, query := range []string{
		`UPDATE accounts SET quota_json='',quota_updated_at=0,quota_error='' WHERE id=?`,
		`DELETE FROM quota_estimates WHERE account_id=?`,
		`DELETE FROM quota_readings WHERE account_id=?`,
	} {
		if _, err := tx.ExecContext(ctx, query, accountID); err != nil {
			return err
		}
	}
	return nil
}
