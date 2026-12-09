package rulesruntime

import (
	"context"
	"sync"

	"pi-gateway/internal/rules"
	"pi-gateway/internal/store"
)

type scopeCache struct {
	mu      sync.Mutex
	engine  *rules.Engine
	version int64
	loaded  bool
}

// LoadScope returns one pinned immutable engine for a request/stream. No
// native rules are inherited from the ChatGPT migration. Empty/inactive scopes
// have a nil engine: HasPhase is nil-safe and nothing parses/copies the body.
func (s *Service) LoadScope(ctx context.Context, scope string) (*rules.Engine, int64, error) {
	if scope == rules.ScopeChatGPT {
		return s.Load(ctx)
	}
	namespace, err := s.store.RulesFor(scope)
	if err != nil {
		return nil, 0, err
	}
	cache := &s.common
	if scope == rules.ScopeGemini {
		cache = &s.gemini
	}
	// Do not serialize all foreground requests behind another request's version
	// query. Only cold snapshot loads/compile need the compile lock.
	version, err := namespace.Version(ctx)
	if err != nil {
		return nil, 0, err
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	// A slower version query may arrive after a newer snapshot was installed.
	// Use that newer immutable engine rather than publishing an older result.
	if cache.loaded && cache.version >= version {
		return cache.engine, cache.version, nil
	}
	// Version zero is seeded empty. No rules can be added without advancing it.
	if version == 0 {
		cache.loaded, cache.version, cache.engine = true, 0, nil
		return nil, 0, nil
	}
	snapshot, err := namespace.LoadRuleSet(ctx)
	if err != nil {
		return nil, 0, err
	}
	engine, err := compileScopeSnapshot(scope, snapshot)
	if err != nil {
		return nil, 0, err
	}
	if !engine.HasPhase(rules.PhaseRequest) && !engine.HasPhase(rules.PhaseResponseEvent) && !engine.HasPhase(rules.PhaseClientRequest) {
		engine = nil
	}
	cache.loaded, cache.engine, cache.version = true, engine, snapshot.Version
	return cache.engine, cache.version, nil
}

func compileScopeSnapshot(scope string, snapshot *store.RuleSetSnapshot) (*rules.Engine, error) {
	defs, err := DecodeSnapshot(snapshot)
	if err != nil {
		return nil, err
	}
	return rules.CompileScope(scope, defs)
}

func ScopeValidator(scope string) store.RuleSetValidator {
	if scope == rules.ScopeChatGPT {
		return ValidateSnapshot
	}
	return func(ctx context.Context, snapshot *store.RuleSetSnapshot) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := compileScopeSnapshot(scope, snapshot)
		return err
	}
}
