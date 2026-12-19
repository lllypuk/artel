package domain

import "slices"

const (
	// RequestPlanMaxTextBytes bounds a single versioned request plan body in UTF-8 bytes.
	RequestPlanMaxTextBytes = 16384

	// RequestPlanMaxCards bounds the number of linked request cards per plan version.
	RequestPlanMaxCards = 100
)

// RequestPlanCard is an immutable structural snapshot of one linked card in a
// request plan version. It intentionally stores only card_id and depends_on so
// both roles can compare versions without exposing private or live fields of
// other cards (such as title, state, consultation, revision, version or transitions).
type RequestPlanCard struct {
	CardID    string   `json:"card_id"`
	DependsOn []string `json:"depends_on"`
}

// RequestPlanVersion is an immutable agreed plan snapshot recorded by the
// coordinator for one work request.
type RequestPlanVersion struct {
	EpicGoalVersion int64             `json:"epic_goal_version,omitempty"`
	RequestID       string            `json:"request_id"`
	Version         int64             `json:"version"`
	Text            string            `json:"text"`
	Cards           []RequestPlanCard `json:"cards"`
	Author          string            `json:"author"`
	CreatedAt       string            `json:"created_at"`
}

// RequestPlanCardDepsChange records a set-level change in one card's frozen
// depends_on list between two plan versions.
type RequestPlanCardDepsChange struct {
	CardID string   `json:"card_id"`
	Before []string `json:"before"`
	After  []string `json:"after"`
}

// RequestPlanDiff summarizes deterministic textual and structural changes
// between two immutable plan versions.
type RequestPlanDiff struct {
	FromVersion      int64                       `json:"from_version"`
	ToVersion        int64                       `json:"to_version"`
	TextChanged      bool                        `json:"text_changed"`
	AddedCardIDs     []string                    `json:"added_card_ids"`
	RemovedCardIDs   []string                    `json:"removed_card_ids"`
	ChangedDependsOn []RequestPlanCardDepsChange `json:"changed_depends_on"`
}

// RequestPlanView returns the requested (or latest) plan version together with
// its immediate predecessor and deterministic diff when a predecessor exists.
// When a request has no recorded plan versions, Current, Previous and Diff are nil.
type RequestPlanView struct {
	RequestID string              `json:"request_id"`
	Current   *RequestPlanVersion `json:"current"`
	Previous  *RequestPlanVersion `json:"previous,omitempty"`
	Diff      *RequestPlanDiff    `json:"diff,omitempty"`
}

// CheckPlanVersion validates an optimistic concurrency version for saving a
// request plan. Expected version 0 is required for the first plan version.
func CheckPlanVersion(expected, actual int64) error {
	if expected < 0 {
		return Invalid("non-negative expected version required")
	}
	if expected != actual {
		return &Error{Code: "conflict", Message: "plan version conflict", CurrentVersion: actual, HasCurrentVersion: true}
	}
	return nil
}

// DiffRequestPlans computes a deterministic comparison between prev and curr.
// Card dependencies are compared as sets (order-independent and deduplicated).
func DiffRequestPlans(prev, curr RequestPlanVersion) RequestPlanDiff {
	prevCards := make(map[string][]string, len(prev.Cards))
	for _, c := range prev.Cards {
		prevCards[c.CardID] = canonicalStringSet(c.DependsOn)
	}
	currCards := make(map[string][]string, len(curr.Cards))
	for _, c := range curr.Cards {
		currCards[c.CardID] = canonicalStringSet(c.DependsOn)
	}

	added := []string{}
	changed := []RequestPlanCardDepsChange{}
	for cardID, afterDeps := range currCards {
		beforeDeps, existed := prevCards[cardID]
		if !existed {
			added = append(added, cardID)
			continue
		}
		if !slices.Equal(beforeDeps, afterDeps) {
			changed = append(changed, RequestPlanCardDepsChange{
				CardID: cardID,
				Before: beforeDeps,
				After:  afterDeps,
			})
		}
	}

	removed := []string{}
	for cardID := range prevCards {
		if _, exists := currCards[cardID]; !exists {
			removed = append(removed, cardID)
		}
	}

	slices.Sort(added)
	slices.Sort(removed)
	slices.SortFunc(changed, func(a, b RequestPlanCardDepsChange) int {
		if a.CardID < b.CardID {
			return -1
		}
		if a.CardID > b.CardID {
			return 1
		}
		return 0
	})

	return RequestPlanDiff{
		FromVersion:      prev.Version,
		ToVersion:        curr.Version,
		TextChanged:      prev.Text != curr.Text,
		AddedCardIDs:     added,
		RemovedCardIDs:   removed,
		ChangedDependsOn: changed,
	}
}

func canonicalStringSet(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}
	out := slices.Clone(values)
	slices.Sort(out)
	return slices.Compact(out)
}
