package accounts

import (
	"context"
	"time"

	"pi-gateway/internal/store"
)

// EligibleProvider is for explicitly registered non-ChatGPT backends. Callers
// cannot turn a missing key, dangling continuation or absent registration into
// an unscoped selection. Never considers credentials from another provider.
func (m *Manager) EligibleProvider(ctx context.Context, key *store.APIKey, provider, clientID, model string, pinned int64) ([]*store.Account, error) {
	if key == nil || provider != store.GeminiProvider || clientID == "" || pinned < 0 {
		return nil, ErrNoAccounts
	}
	current, err := m.currentKey(ctx, key)
	if err != nil {
		return nil, err
	}
	all, err := m.store.EligibleProviderAccounts(ctx, provider, clientID, current)
	if err != nil {
		return nil, acquisitionQueryError(ctx, err)
	}
	return m.filterProviderPolicy(ctx, current, all, model, pinned, false)
}

func (m *Manager) AcquireProvider(ctx context.Context, key *store.APIKey, provider, clientID, model string, pinned int64) (*store.Account, func(), error) {
	m.mu.Lock()
	timeout := m.waitTimeout
	m.mu.Unlock()
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		pool, err := m.EligibleProvider(ctx, key, provider, clientID, model, pinned)
		if err != nil {
			return nil, nil, err
		}
		if len(pool) == 0 {
			return nil, nil, ErrNoAccounts
		}
		for _, candidate := range m.orderForProvider(provider, pool, m.resolveStrategy(key)) {
			if !m.tryReserve(candidate) {
				continue
			}
			release := m.pinnedRelease(candidate.ID)
			fresh, e := m.EligibleProvider(ctx, key, provider, clientID, model, candidate.ID)
			if e != nil || len(fresh) != 1 || ctx.Err() != nil {
				release()
				if e != nil {
					return nil, nil, e
				}
				if ctx.Err() != nil {
					return nil, nil, ctx.Err()
				}
				return nil, nil, ErrNoAccounts
			}
			return fresh[0], release, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-timer.C:
			return nil, nil, ErrAccountConcurrency
		case <-ticker.C:
		}
	}
}
