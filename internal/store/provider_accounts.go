package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

const (
	ChatGPTProvider = "chatgpt"
	GeminiProvider  = "gemini"
)

var ErrAccountProvider = errors.New("store: invalid account provider")

// Typed accounts share the existing accounting identity, group permissions,
// proxy binding and concurrency fields. New provider tokens are NEVER stored in
// the legacy ChatGPT/Codex token columns or included in the account projection.
const providerAccountsSchemaDDL = `
CREATE TABLE IF NOT EXISTS provider_oauth_settings (
 provider TEXT PRIMARY KEY,
 client_id TEXT NOT NULL DEFAULT '',
 client_secret TEXT NOT NULL DEFAULT '',
 app_name TEXT NOT NULL,
 app_version TEXT NOT NULL
);
INSERT INTO provider_oauth_settings(provider,app_name,app_version)
 VALUES ('gemini','Pi-Gateway','dev') ON CONFLICT(provider) DO NOTHING;
CREATE TABLE IF NOT EXISTS provider_account_credentials (
 account_row_id INTEGER PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
 client_id TEXT NOT NULL,
 access_token TEXT NOT NULL,
 refresh_token TEXT NOT NULL,
 dpop_key TEXT NOT NULL,
 dpop_nonce TEXT NOT NULL DEFAULT '',
 revision INTEGER NOT NULL DEFAULT 1,
 refresh_owner TEXT NOT NULL DEFAULT '',
 refresh_until INTEGER NOT NULL DEFAULT 0
);
`

type ProviderOAuthSettings struct {
	ClientID     string `json:"-"`
	ClientSecret string `json:"-"`
	AppName      string `json:"-"`
	AppVersion   string `json:"-"`
}

func (s *Store) GeminiOAuthSettings(ctx context.Context) (ProviderOAuthSettings, error) {
	var c ProviderOAuthSettings
	err := s.QueryRowContext(ctx, `SELECT client_id,client_secret,app_name,app_version FROM provider_oauth_settings WHERE provider='gemini'`).Scan(&c.ClientID, &c.ClientSecret, &c.AppName, &c.AppVersion)
	return c, err
}

// A missing secret preserves it; changing client ID must not silently carry a
// secret across registrations. Existing account grants remain bound to their ID.
func (s *Store) SetGeminiOAuthSettings(ctx context.Context, clientID, appName, appVersion string, secret *string) error {
	var v any
	if secret != nil {
		v = *secret
	}
	_, err := s.ExecContext(ctx, `UPDATE provider_oauth_settings SET
	client_secret=COALESCE(?,CASE WHEN client_id=? THEN client_secret ELSE '' END),
	client_id=?,app_name=?,app_version=? WHERE provider='gemini'`, v, clientID, clientID, appName, appVersion)
	return err
}

// ProviderCredential is private, deliberately not serializable. Its contents
// never pass through account list, export, rules, capture or audit responses.
type ProviderCredential struct {
	GrantID   string `json:"-"`
	ClientID  string `json:"-"`
	Access    string `json:"-"`
	Refresh   string `json:"-"`
	DPoPKey   string `json:"-"`
	DPoPNonce string `json:"-"`
	ExpiresAt int64  `json:"-"`
	Revision  int64  `json:"-"`
}

func (s *Store) CreateGeminiAccount(ctx context.Context, name string, proxyID *int64, groups []int64, cred ProviderCredential) (*Account, error) {
	if strings.TrimSpace(name) == "" || len(name) > 200 || cred.ClientID == "" || cred.Access == "" || cred.Refresh == "" || cred.DPoPKey == "" || cred.ExpiresAt <= 0 {
		return nil, ErrInvalidPolicy
	}
	id, err := withStoreTransaction(s, ctx, nil, func(tx *storeTx) (int64, error) {
		now := NowMS()
		// The registration check is part of the write. A changed configuration
		// cannot finish a sign-in as an account for the new registration.
		res, e := tx.ExecContext(ctx, `UPDATE provider_oauth_settings SET client_id=client_id WHERE provider='gemini' AND client_id=? AND client_secret<>''`, cred.ClientID)
		if e != nil {
			return 0, e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return 0, e
		}
		if n != 1 {
			return 0, ErrAccountProvider
		}
		id, e := s.insertID(ctx, tx, `INSERT INTO accounts(provider,account_id,name,proxy_id,status,expires_at,last_refresh_at,created_at,updated_at) VALUES ('gemini',?,?,?,'ready',?,?,?,?)`, "gemini:"+uuid.NewString(), strings.TrimSpace(name), proxyID, cred.ExpiresAt, now, now, now)
		if e != nil {
			return 0, e
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO provider_account_credentials(account_row_id,client_id,access_token,refresh_token,dpop_key,dpop_nonce)
		 VALUES (?,?,?,?,?,?)`, id, cred.ClientID, cred.Access, cred.Refresh, cred.DPoPKey, cred.DPoPNonce); e != nil {
			return 0, e
		}
		if e = replaceAccountGroups(ctx, tx, id, groups); e != nil {
			return 0, e
		}
		return id, tx.Commit()
	})
	if err != nil {
		return nil, err
	}
	return s.GetProviderAccount(ctx, GeminiProvider, id)
}

func (s *Store) GetProviderAccount(ctx context.Context, provider string, id int64) (*Account, error) {
	if provider != GeminiProvider && provider != ChatGPTProvider {
		return nil, ErrAccountProvider
	}
	a, err := scanAccount(s.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM accounts WHERE provider=? AND id=?`, provider, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

// ListProviderAccounts accepts "all" only for management screens
// assigning shared groups/proxies. It is NOT a data-plane scheduling method.
func (s *Store) ListProviderAccounts(ctx context.Context, provider string) ([]*Account, error) {
	query := `SELECT ` + accountColumns + ` FROM accounts`
	var args []any
	switch provider {
	case ChatGPTProvider, GeminiProvider:
		query += " WHERE provider=?"
		args = append(args, provider)
	case "all":
	default:
		return nil, ErrAccountProvider
	}
	rows, err := s.QueryContext(ctx, query+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Account{}
	for rows.Next() {
		a, e := scanAccount(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) PatchGeminiAccount(ctx context.Context, id int64, p AccountManagementPatch) error {
	if p.SupplementalModels != nil || p.UpstreamProtocol != nil {
		return ErrInvalidPolicy
	}
	sets, args, err := accountManagementUpdate(p)
	if err != nil {
		return err
	}
	return s.withTransaction(ctx, nil, func(tx *storeTx) error {
		return tx.patchAccountManagementFields(ctx, GeminiProvider, id, p, sets, args)
	})
}
func (s *Store) DeleteGeminiAccount(ctx context.Context, id int64) error {
	return s.withTransaction(ctx, nil, func(tx *storeTx) error { return tx.deleteAccount(ctx, GeminiProvider, id) })
}

func (s *Store) GeminiCredential(ctx context.Context, id int64) (ProviderCredential, error) {
	var c ProviderCredential
	err := s.QueryRowContext(ctx, `SELECT a.account_id,c.client_id,c.access_token,c.refresh_token,c.dpop_key,c.dpop_nonce,a.expires_at,c.revision
	FROM provider_account_credentials c JOIN accounts a ON a.id=c.account_row_id WHERE a.id=? AND a.provider='gemini' AND a.enabled=1 AND a.status NOT IN ('invalid','banned','expired','quota_exhausted') AND EXISTS (SELECT 1 FROM provider_oauth_settings p WHERE p.provider='gemini' AND p.client_id=c.client_id AND p.client_secret<>'')`, id).Scan(&c.GrantID, &c.ClientID, &c.Access, &c.Refresh, &c.DPoPKey, &c.DPoPNonce, &c.ExpiresAt, &c.Revision)
	return c, err
}

// A short database lease protects the refresh grant and its bound nonce across
// processes. No transaction or connection is held while calling Google.
func (s *Store) ClaimGeminiRefresh(ctx context.Context, id, revision int64, owner string, now, until int64) (bool, error) {
	res, err := s.ExecContext(ctx, `UPDATE provider_account_credentials SET refresh_owner=?,refresh_until=?
	WHERE account_row_id=? AND revision=? AND refresh_until<=?`, owner, until, id, revision, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Mark only a definitive revocation for the same grant/version. Transport or
// server failures leave the account usable for a later request.
func (s *Store) FailGeminiRefresh(ctx context.Context, id, revision int64, owner string, invalid bool) error {
	return s.withTransaction(ctx, nil, func(tx *storeTx) error {
		res, err := tx.ExecContext(ctx, `UPDATE provider_account_credentials SET refresh_owner='',refresh_until=0 WHERE account_row_id=? AND revision=? AND refresh_owner=?`, id, revision, owner)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 1 && invalid {
			_, err = tx.ExecContext(ctx, `UPDATE accounts SET status='invalid',last_error='Reconnect the Gemini account',updated_at=? WHERE id=? AND provider='gemini'`, NowMS(), id)
			if err != nil {
				return err
			}
		}
		return tx.Commit()
	})
}

func (s *Store) GeminiGrantRevision(ctx context.Context, id int64) (int64, error) {
	var rev int64
	err := s.QueryRowContext(ctx, `SELECT c.revision FROM provider_account_credentials c JOIN accounts a ON a.id=c.account_row_id WHERE a.provider='gemini' AND a.id=?`, id).Scan(&rev)
	return rev, err
}

// Relinking is an explicit admin operation: leave ID, policy, enablement,
// proxy, usage and group memberships intact. A racing prior grant cannot win.
func (s *Store) ReplaceGeminiGrant(ctx context.Context, id, revision int64, c ProviderCredential) error {
	return s.withTransaction(ctx, nil, func(tx *storeTx) error {
		res, err := tx.ExecContext(ctx, `UPDATE provider_account_credentials SET client_id=?,access_token=?,refresh_token=?,dpop_key=?,dpop_nonce=?,revision=revision+1,refresh_owner='',refresh_until=0 WHERE account_row_id=? AND revision=? AND EXISTS (SELECT 1 FROM provider_oauth_settings p WHERE p.provider='gemini' AND p.client_id=? AND p.client_secret<>'')`, c.ClientID, c.Access, c.Refresh, c.DPoPKey, c.DPoPNonce, id, revision, c.ClientID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("Gemini account or registration changed; start sign-in again")
		}
		now := NowMS()
		if _, err = tx.ExecContext(ctx, `UPDATE accounts SET account_id=?,status='ready',last_error='',cooldown_until=0,cooldown_kind='',consecutive_failures=0,last_refresh_at=?,expires_at=?,updated_at=? WHERE id=? AND provider='gemini'`, "gemini:"+uuid.NewString(), now, c.ExpiresAt, now, id); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func (s *Store) FinishGeminiRefresh(ctx context.Context, id, revision int64, owner string, cred ProviderCredential) error {
	return s.withTransaction(ctx, nil, func(tx *storeTx) error {
		res, err := tx.ExecContext(ctx, `UPDATE provider_account_credentials SET access_token=?,refresh_token=?,dpop_key=?,dpop_nonce=?,
		revision=revision+1,refresh_owner='',refresh_until=0 WHERE account_row_id=? AND revision=? AND refresh_owner=? AND client_id=?`,
			cred.Access, cred.Refresh, cred.DPoPKey, cred.DPoPNonce, id, revision, owner, cred.ClientID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("Gemini credential changed during refresh")
		}
		now := NowMS()
		if _, err = tx.ExecContext(ctx, `UPDATE accounts SET expires_at=?,last_refresh_at=?,updated_at=?,status='ready',last_error='' WHERE id=? AND provider='gemini'`, cred.ExpiresAt, now, now, id); err != nil {
			return err
		}
		return tx.Commit()
	})
}
