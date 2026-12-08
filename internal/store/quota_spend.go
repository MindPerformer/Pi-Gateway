package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
)

const QuotaSpendSchemaSQL = `
CREATE TABLE IF NOT EXISTS quota_readings (
 account_id INTEGER NOT NULL,
 limit_id TEXT NOT NULL,
 role TEXT NOT NULL,
 read_at INTEGER NOT NULL,
 used_percent REAL NOT NULL,
 reset_at INTEGER NOT NULL,
 window_seconds INTEGER NOT NULL,
 has_balance INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(account_id,limit_id,role,read_at)
);
`

type QuotaReading struct {
	At, ResetAt, WindowSeconds int64
	UsedPercent                float64
	HasBalance                 bool
}

// RecordQuotaSnapshotJSON records fresh successful readings only. The quota
// package depends on store, so persistence reads just its wire fields here.
func (s *Store) RecordQuotaSnapshotJSON(ctx context.Context, accountID int64, snapshotJSON string) error {
	_, err := withStoreTransaction(s, ctx, nil, func(tx *storeTx) (struct{}, error) {
		if err := tx.recordQuotaSnapshotJSON(ctx, accountID, snapshotJSON); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

func (tx *storeTx) recordQuotaSnapshotJSON(ctx context.Context, accountID int64, snapshotJSON string) error {
	var snapshot struct {
		Report *struct {
			FetchedAt int64  `json:"fetched_at"`
			Error     string `json:"error"`
			Credits   *struct {
				Has       bool    `json:"has_credits"`
				Unlimited bool    `json:"unlimited"`
				Balance   *string `json:"balance"`
			} `json:"credits"`
			Windows []struct {
				LimitID       string  `json:"limit_id"`
				Role          string  `json:"role"`
				UsedPercent   float64 `json:"used_percent"`
				ResetAt       int64   `json:"reset_at"`
				WindowSeconds int64   `json:"window_seconds"`
			} `json:"windows"`
		} `json:"report"`
	}
	if err := json.Unmarshal([]byte(snapshotJSON), &snapshot); err != nil {
		return err
	}
	report := snapshot.Report
	if report == nil || report.FetchedAt <= 0 || report.Error != "" {
		return nil
	}
	hasBalance := false
	if c := report.Credits; c != nil && c.Has && !c.Unlimited && c.Balance != nil {
		amount, err := strconv.ParseFloat(strings.TrimSpace(*c.Balance), 64)
		hasBalance = err == nil && !math.IsNaN(amount) && !math.IsInf(amount, 0) && amount > 0
	}
	for _, window := range report.Windows {
		if window.LimitID != "codex" {
			continue
		}
		if math.IsNaN(window.UsedPercent) || math.IsInf(window.UsedPercent, 0) || window.UsedPercent < 0 || window.UsedPercent > 100 {
			continue
		}
		if window.ResetAt > 0 && window.ResetAt <= report.FetchedAt {
			continue
		}
		var last QuotaReading
		err := tx.QueryRowContext(ctx, `SELECT read_at,used_percent,reset_at,has_balance FROM quota_readings WHERE account_id=? AND limit_id=? AND role=? ORDER BY read_at DESC LIMIT 1`,
			accountID, window.LimitID, window.Role).Scan(&last.At, &last.UsedPercent, &last.ResetAt, &last.HasBalance)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && (last.At >= report.FetchedAt || last.UsedPercent == window.UsedPercent && last.ResetAt == window.ResetAt && last.HasBalance == hasBalance && report.FetchedAt-last.At < int64(5*time.Minute/time.Millisecond)) {
			continue
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO quota_readings(account_id,limit_id,role,read_at,used_percent,reset_at,window_seconds,has_balance)
 VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(account_id,limit_id,role,read_at) DO NOTHING`,
			accountID, window.LimitID, window.Role, report.FetchedAt, window.UsedPercent, window.ResetAt, window.WindowSeconds, boolToInt(hasBalance))
		if err != nil {
			return err
		}
		// Keep the same 45-day horizon and 6,000-point bound as Magpie, per
		// window. The primary-key order also serves these retention reads.
		_, err = tx.ExecContext(ctx, `DELETE FROM quota_readings WHERE account_id=? AND limit_id=? AND role=? AND
 (read_at<? OR read_at<(SELECT read_at FROM quota_readings WHERE account_id=? AND limit_id=? AND role=? ORDER BY read_at DESC LIMIT 1 OFFSET 5999))`,
			accountID, window.LimitID, window.Role, report.FetchedAt-int64(45*24*time.Hour/time.Millisecond), accountID, window.LimitID, window.Role)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) QuotaReadings(ctx context.Context, accountID int64, limitID, role string, since, until int64) ([]QuotaReading, error) {
	rows, err := s.QueryContext(ctx, `SELECT read_at,used_percent,reset_at,window_seconds,has_balance FROM quota_readings
 WHERE account_id=? AND limit_id=? AND role=? AND read_at>=? AND read_at<=? ORDER BY read_at`, accountID, limitID, role, since, until)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuotaReading
	for rows.Next() {
		var reading QuotaReading
		if err := rows.Scan(&reading.At, &reading.UsedPercent, &reading.ResetAt, &reading.WindowSeconds, &reading.HasBalance); err != nil {
			return nil, err
		}
		out = append(out, reading)
	}
	return out, rows.Err()
}
