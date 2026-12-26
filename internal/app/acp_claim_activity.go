package app

import "sync"

// ACPClaimActivityStats captures privacy-safe per-claim API call counters
// observed directly by arteld during an active turn.
type ACPClaimActivityStats struct {
	Calls  int
	Errors int
}

// ACPClaimActivityTracker observes in memory how many authenticated API calls
// (and HTTP error refusals) an active turn claim made to arteld (via artelctl
// requests or the scoped stdio MCP bridge). It stores only opaque claim IDs
// and numeric counters, never request payloads, prompts, or credentials.
type ACPClaimActivityTracker struct {
	mu     sync.Mutex
	active map[string]ACPClaimActivityStats
}

// NewACPClaimActivityTracker returns an initialized per-claim channel tracker.
func NewACPClaimActivityTracker() *ACPClaimActivityTracker {
	return &ACPClaimActivityTracker{active: make(map[string]ACPClaimActivityStats)}
}

// Begin starts tracking an active turn claim.
func (t *ACPClaimActivityTracker) Begin(claim string) {
	if t == nil || claim == "" {
		return
	}
	t.mu.Lock()
	if t.active == nil {
		t.active = make(map[string]ACPClaimActivityStats)
	}
	t.active[claim] = ACPClaimActivityStats{}
	t.mu.Unlock()
}

// RecordCall increments the authenticated API call counter for a tracked claim.
func (t *ACPClaimActivityTracker) RecordCall(claim string) {
	if t == nil || claim == "" {
		return
	}
	t.mu.Lock()
	if st, tracked := t.active[claim]; tracked {
		st.Calls++
		t.active[claim] = st
	}
	t.mu.Unlock()
}

// RecordError increments the server-refused API error counter for a tracked claim.
func (t *ACPClaimActivityTracker) RecordError(claim string) {
	if t == nil || claim == "" {
		return
	}
	t.mu.Lock()
	if st, tracked := t.active[claim]; tracked {
		st.Errors++
		t.active[claim] = st
	}
	t.mu.Unlock()
}

// Consume returns whether the claim reached arteld and removes its tracking entry.
func (t *ACPClaimActivityTracker) Consume(claim string) (reached bool, tracked bool) {
	st, tracked := t.ConsumeStats(claim)
	return st.Calls > 0, tracked
}

// ConsumeStats returns the per-claim API call/error counts and removes its tracking entry.
func (t *ACPClaimActivityTracker) ConsumeStats(claim string) (stats ACPClaimActivityStats, tracked bool) {
	if t == nil || claim == "" {
		return ACPClaimActivityStats{}, false
	}
	t.mu.Lock()
	stats, tracked = t.active[claim]
	delete(t.active, claim)
	t.mu.Unlock()
	return stats, tracked
}

// Cancel deletes a claim entry without consuming its state (safe in defer).
func (t *ACPClaimActivityTracker) Cancel(claim string) {
	if t == nil || claim == "" {
		return
	}
	t.mu.Lock()
	delete(t.active, claim)
	t.mu.Unlock()
}
