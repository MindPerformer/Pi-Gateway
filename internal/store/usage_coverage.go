package store

import (
	"sync"
	"sync/atomic"
)

// Quota extrapolation depends on the first settled request in the entire
// retained ledger, not just this account. Normal settlements do not move
// that boundary; backfilled or out-of-order earlier settlements can.
type usageCoverageState struct {
	mu       sync.Mutex
	revision atomic.Uint64
	known    bool
	first    int64
}

// QuotaCoverageRevision is a separate dependency of linked-account views.
// Unlinked accounts need only their own consumption and the pricing epoch.
func (s *Store) QuotaCoverageRevision() uint64 {
	return s.usageCoverage.revision.Load()
}

// observeUsageCoverage records the SQL boundary without letting a slow
// reader overwrite a newer boundary published during its query.
func (s *Store) observeUsageCoverage(first int64, revision uint64) {
	c := &s.usageCoverage
	c.mu.Lock()
	defer c.mu.Unlock()
	if revision != c.revision.Load() {
		return
	}
	if c.known && first != c.first {
		c.revision.Add(1)
	}
	c.known, c.first = true, first
}

func (s *Store) noteUsageSettlementCoverage(startedAt int64) {
	c := &s.usageCoverage
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.known {
		// A first coverage query might already be in flight.
		c.revision.Add(1)
		return
	}
	if c.first == 0 || startedAt < c.first {
		c.first = startedAt
		c.revision.Add(1)
	}
}

func (s *Store) invalidateUsageHistory() {
	s.invalidateAccountUsageRevisions()
	c := &s.usageCoverage
	c.mu.Lock()
	defer c.mu.Unlock()
	c.known = false
	c.revision.Add(1)
}
