package store

import (
	"context"
	"database/sql"
	"fmt"
)

// Keep the established ChatGPT rows, IDs, migration markers and database lock
// untouched. New scopes start empty, with independent revisions and no ambient
// ChatGPT defaults. Both tables are installed by the normal DB migration.
const providerRulesSchemaDDL = `
CREATE TABLE IF NOT EXISTS provider_rule_sets (
 scope TEXT PRIMARY KEY CHECK(scope IN ('gemini','common')),
 version INTEGER NOT NULL DEFAULT 0,
 updated_at INTEGER NOT NULL DEFAULT 0
);
INSERT INTO provider_rule_sets(scope) VALUES ('gemini'),('common') ON CONFLICT(scope) DO NOTHING;
CREATE TABLE IF NOT EXISTS provider_rules (
 scope TEXT NOT NULL REFERENCES provider_rule_sets(scope),
 id TEXT NOT NULL,
 rule_json TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision > 0),
 name TEXT NOT NULL,
 description TEXT NOT NULL DEFAULT '',
 phase TEXT NOT NULL,
 enabled INTEGER NOT NULL DEFAULT 1,
 priority INTEGER NOT NULL DEFAULT 0,
 order_index INTEGER NOT NULL DEFAULT 0,
 created_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL,
 legacy_name TEXT NOT NULL DEFAULT '',
 source TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(scope,id)
);
CREATE INDEX IF NOT EXISTS idx_provider_rules_order ON provider_rules(scope,phase,priority,order_index,id);
`

// RuleNamespace is selected and validated before any SQL is built. No table or
// column name comes from a caller. The zero value is not a valid namespace.
type RuleNamespace struct {
	store *Store
	scope string
}

func (s *Store) RulesFor(scope string) (*RuleNamespace, error) {
	switch scope {
	case "chatgpt", "gemini", "common":
		return &RuleNamespace{store: s, scope: scope}, nil
	default:
		return nil, fmt.Errorf("%w: unknown rule provider %q", ErrRuleInvalid, scope)
	}
}

func (n *RuleNamespace) Scope() string { return n.scope }

func (n *RuleNamespace) Version(ctx context.Context) (int64, error) {
	if n.scope == "chatgpt" {
		return n.store.RuleSetVersion(ctx)
	}
	var version int64
	err := n.store.QueryRowContext(ctx, `SELECT version FROM provider_rule_sets WHERE scope=?`, n.scope).Scan(&version)
	return version, err
}

func (n *RuleNamespace) LoadRuleSet(ctx context.Context) (*RuleSetSnapshot, error) {
	if n.scope == "chatgpt" {
		return n.store.LoadRuleSet(ctx)
	}
	return withStoreTransaction(n.store, ctx, &sql.TxOptions{ReadOnly: true}, func(tx *storeTx) (*RuleSetSnapshot, error) {
		snapshot, err := loadScopedRulesTx(ctx, tx, n.scope)
		if err != nil {
			return nil, err
		}
		return snapshot, tx.Commit()
	})
}

func (n *RuleNamespace) ListRules(ctx context.Context, filter RuleListFilter) (*RulePage, error) {
	return n.store.listRuleScope(ctx, n.scope, filter)
}

func (n *RuleNamespace) PublishRules(ctx context.Context, expectedVersion *int64, changes []RuleChange, validate RuleSetValidator) (*RuleSetSnapshot, error) {
	if n.scope == "chatgpt" {
		return n.store.PublishRules(ctx, expectedVersion, changes, validate)
	}
	if validate == nil || len(changes) == 0 {
		return nil, fmt.Errorf("%w: changes and validator are required", ErrRuleInvalid)
	}
	for _, c := range changes {
		if c.Legacy != nil || c.LegacyName != "" {
			return nil, fmt.Errorf("%w: legacy middleware is ChatGPT only", ErrRuleInvalid)
		}
	}
	return withScopedRulePublication(n.store, ctx, n.scope, func(tx *storeTx) (*RuleSetSnapshot, error) {
		return tx.publishRuleScope(ctx, n.scope, expectedVersion, changes, validate)
	})
}
