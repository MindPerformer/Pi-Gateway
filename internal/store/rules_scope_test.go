package store

import (
	"errors"
	"sync"
	"testing"
)

// Shared by both the on-disk multi-connection SQLite test and the optional
// postgres migration integration suite, including cross-gateway publication.
func exerciseProviderRulePublication(t *testing.T, a, b *Store) {
	t.Helper()
	ctx := t.Context()
	common, err := a.RulesFor("common")
	if err != nil {
		t.Fatal(err)
	}
	gemini, err := a.RulesFor("gemini")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := b.RulesFor("gemini")
	if err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	one := int64(1)
	for _, n := range []*RuleNamespace{common, gemini} {
		if _, err := n.PublishRules(ctx, &zero, []RuleChange{{Kind: "create", ID: "same-provider-local-id", Rule: testRuleJSON(n.scope, 2)}, {Kind: "create", ID: "neighbor", Rule: testRuleJSON("other", 1)}}, acceptRuleSet); err != nil {
			t.Fatal(n.scope, err)
		}
	}
	legacyBefore, err := a.RuleSetVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Two different gateway processes must not both publish on version 1.
	var wg sync.WaitGroup
	out := make(chan error, 2)
	for _, n := range []*RuleNamespace{peer, gemini} {
		wg.Add(1)
		go func(n *RuleNamespace) {
			defer wg.Done()
			_, err := n.PublishRules(ctx, &one, []RuleChange{{Kind: "move_up", ID: "same-provider-local-id", ExpectedRevision: 1}}, acceptRuleSet)
			out <- err
		}(n)
	}
	wg.Wait()
	close(out)
	ok, stale := 0, 0
	for err := range out {
		if err == nil {
			ok++
		} else if errors.Is(err, ErrRuleConflict) {
			stale++
		} else {
			t.Fatal(err)
		}
	}
	if ok != 1 || stale != 1 {
		t.Fatalf("CAS winners=%d stale=%d", ok, stale)
	}
	for _, entry := range []struct {
		scope    *RuleNamespace
		revision int64
		first    string
	}{{gemini, 2, "same-provider-local-id"}, {common, 1, "neighbor"}} {
		snap, err := entry.scope.LoadRuleSet(ctx)
		if err != nil || snap.Version != entry.revision || len(snap.Rules) != 2 || snap.Rules[0].ID != entry.first {
			t.Fatalf("namespace snapshot %s: %+v %v", entry.scope.scope, snap, err)
		}
		page, err := entry.scope.ListRules(ctx, RuleListFilter{PageSize: 1, Search: entry.scope.scope})
		if err != nil || page.Version != entry.revision || page.Total != 1 || len(page.Rules) != 1 || page.Rules[0].Name != entry.scope.scope {
			t.Fatalf("scoped search %s: %+v %v", entry.scope.scope, page, err)
		}
	}
	v, err := a.RuleSetVersion(ctx)
	if err != nil || v != legacyBefore {
		t.Fatal("publication changed ChatGPT", v, err)
	}
}
