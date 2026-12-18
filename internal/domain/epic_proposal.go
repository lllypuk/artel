package domain

import (
	"reflect"
	"slices"
)

// EpicWork freezes the effective conditions for both participants. A zero
// version suspends work without rewriting the last accepted result.
type EpicWork struct {
	GoalID     string               `json:"goal_id"`
	Version    int64                `json:"version"`
	Goal       string               `json:"goal"`
	Boundaries []string             `json:"boundaries"`
	Criteria   []EpicGoalCriterion  `json:"criteria"`
	Item       EpicGoalDeliveryItem `json:"item"`
}

type EpicPlanRef struct {
	RequestID   string `json:"request_id"`
	Version     int64  `json:"version"`
	GoalVersion int64  `json:"goal_version"`
}

type EpicProposalDiff struct {
	FromVersion       int64    `json:"from_version"`
	GoalChanged       bool     `json:"goal_changed"`
	BoundariesChanged bool     `json:"boundaries_changed"`
	ChangedCriteria   []string `json:"changed_criteria"`
	AffectedItems     []string `json:"affected_items"`
}

func (v EpicGoalVersion) WorkFor(item EpicGoalDeliveryItem) EpicWork {
	w := EpicWork{GoalID: v.GoalID, Version: v.Version, Goal: v.Goal, Boundaries: v.Boundaries, Item: item}
	for _, c := range v.Criteria {
		if slices.Contains(item.CriteriaIDs, c.ID) {
			w.Criteria = append(w.Criteria, c)
		}
	}
	return w
}

// ValidateEpicProposal supplements the legacy explicit-link contract.
func ValidateEpicProposal(v EpicGoalVersion, prev *EpicGoalVersion) error {
	if err := ValidateEpicGoalVersion(v, prev); err != nil {
		return err
	}
	graph := map[string][]string{}
	covered := map[string]bool{}
	for _, item := range v.DeliveryScope {
		if len(item.CriteriaIDs) == 0 {
			return Invalid("each item needs criteria")
		}
		for _, id := range item.CriteriaIDs {
			covered[id] = true
		}
		graph[item.Key] = item.DependsOn
	}
	for _, c := range v.Criteria {
		if !validEpicGoalText(c.Check, EpicGoalMaxCriterionDescBytes, true) {
			return Invalid("criterion check required")
		}
		if c.Required && !covered[c.ID] {
			return Invalid("required criterion has no work")
		}
	}
	return validateEpicGraph(graph)
}

func validateEpicGraph(graph map[string][]string) error {
	visiting, done := map[string]bool{}, map[string]bool{}
	var visit func(string) bool
	visit = func(key string) bool {
		deps, ok := graph[key]
		if !ok || visiting[key] {
			return false
		}
		if done[key] {
			return true
		}
		visiting[key] = true
		seen := map[string]bool{}
		for _, dep := range deps {
			if seen[dep] || !visit(dep) {
				return false
			}
			seen[dep] = true
		}
		visiting[key] = false
		done[key] = true
		return true
	}
	for key := range graph {
		if !visit(key) {
			return Invalid("missing, duplicate or cyclic item dependency")
		}
	}
	return nil
}

func sortedKeys(keys []string) []string { return slices.Sorted(slices.Values(keys)) }

func itemMap(v EpicGoalVersion) map[string]EpicGoalDeliveryItem {
	items := map[string]EpicGoalDeliveryItem{}
	for _, i := range v.DeliveryScope {
		i.CriteriaIDs = sortedKeys(i.CriteriaIDs)
		i.DependsOn = sortedKeys(i.DependsOn)
		items[i.Key] = i
	}
	return items
}

func changedCriteria(prev, next EpicGoalVersion) []string {
	old := map[string]EpicGoalCriterion{}
	for _, c := range prev.Criteria {
		old[c.ID] = c
	}
	for _, c := range next.Criteria {
		if old[c.ID] == c {
			delete(old, c.ID)
		} else {
			old[c.ID] = c
		}
	}
	changed := []string{}
	for id := range old {
		changed = append(changed, id)
	}
	slices.Sort(changed)
	return changed
}

// DiffEpicProposal compares stable identities, then propagates changes through
// the new graph. Removing an edge already changes its destination.
func DiffEpicProposal(prev, next EpicGoalVersion) *EpicProposalDiff {
	d := &EpicProposalDiff{FromVersion: prev.Version, GoalChanged: prev.Goal != next.Goal,
		BoundariesChanged: !slices.Equal(sortedKeys(prev.Boundaries), sortedKeys(next.Boundaries)),
		ChangedCriteria:   changedCriteria(prev, next), AffectedItems: []string{}}
	before, after := itemMap(prev), itemMap(next)
	affected := map[string]bool{}
	for k := range before {
		if _, ok := after[k]; !ok {
			affected[k] = true
		}
	}
	for k, item := range after {
		if d.GoalChanged || d.BoundariesChanged || !reflect.DeepEqual(before[k], item) ||
			slices.ContainsFunc(item.CriteriaIDs, func(id string) bool { return slices.Contains(d.ChangedCriteria, id) }) {
			affected[k] = true
		}
	}
	for count := -1; count != len(affected); {
		count = len(affected)
		for k, item := range after {
			for _, dep := range item.DependsOn {
				if affected[dep] {
					affected[k] = true
				}
			}
		}
	}
	for k := range affected {
		d.AffectedItems = append(d.AffectedItems, k)
	}
	slices.Sort(d.AffectedItems)
	return d
}
