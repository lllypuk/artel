package app

import "sync"

// ACPClaimActivityTracker observes in memory whether an active turn claim made
// at least one authenticated API call to arteld (via artelctl requests or the
// scoped stdio MCP bridge). It stores only opaque claim IDs and booleans, never
// request payloads, prompts, or credentials.
type ACPClaimActivityTracker struct {
	mu     sync.Mutex
	active map[string]bool
}

// NewACPClaimActivityTracker returns an initialized per-claim channel tracker.
func NewACPClaimActivityTracker() *ACPClaimActivityTracker {
	return &ACPClaimActivityTracker{active: make(map[string]bool)}
}

// Begin starts tracking an active turn claim.
func (t *ACPClaimActivityTracker) Begin(claim string) {
	if t == nil || claim == "" {
		return
	}
	t.mu.Lock()
	if t.active == nil {
		t.active = make(map[string]bool)
	}
	t.active[claim] = false
	t.mu.Unlock()
}

// RecordCall marks an already-tracked active claim as having reached arteld.
// Unknown or finished claims are ignored so the map remains bounded by live turns.
func (t *ACPClaimActivityTracker) RecordCall(claim string) {
	if t == nil || claim == "" {
		return
	}
	t.mu.Lock()
	if _, tracked := t.active[claim]; tracked {
		t.active[claim] = true
	}
	t.mu.Unlock()
}

// Consume returns whether the claim reached arteld and removes its tracking entry.
func (t *ACPClaimActivityTracker) Consume(claim string) (reached bool, tracked bool) {
	if t == nil || claim == "" {
		return false, false
	}
	t.mu.Lock()
	reached, tracked = t.active[claim]
	delete(t.active, claim)
	t.mu.Unlock()
	return reached, tracked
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
