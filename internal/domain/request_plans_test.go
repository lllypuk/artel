package domain

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// Observable failure: allowing negative expected_version or rejecting 0 for the
// first version breaks plan creation/validation, and omitting CurrentVersion on
// conflict leaves callers unable to inspect the latest version.
// Coverage gap: CheckVersion forbids 0 and no existing test covers CheckPlanVersion.
func TestCheckPlanVersion(t *testing.T) {
	if err := CheckPlanVersion(0, 0); err != nil {
		t.Fatalf("expected 0==0 to succeed, got %v", err)
	}
	if err := CheckPlanVersion(2, 2); err != nil {
		t.Fatalf("expected 2==2 to succeed, got %v", err)
	}

	var domErr *Error
	if err := CheckPlanVersion(-1, 0); !errors.As(err, &domErr) || domErr.Code != "invalid_request" {
		t.Fatalf("expected invalid_request for -1, got %v", err)
	}
	if err := CheckPlanVersion(0, 1); !errors.As(err, &domErr) || domErr.Code != "conflict" || domErr.CurrentVersion != 1 {
		t.Fatalf("expected conflict with CurrentVersion=1 for 0 vs 1, got %+v", err)
	}
	if err := CheckPlanVersion(1, 3); !errors.As(err, &domErr) || domErr.Code != "conflict" || domErr.CurrentVersion != 3 {
		t.Fatalf("expected conflict with CurrentVersion=3 for 1 vs 3, got %+v", err)
	}
	if err := CheckPlanVersion(2, 0); !errors.As(err, &domErr) || domErr.Code != "conflict" || domErr.CurrentVersion != 0 || !domErr.HasCurrentVersion {
		t.Fatalf("expected conflict with CurrentVersion=0 for 2 vs 0, got %+v", err)
	}
	assertPlanConflictErrorJSON(t, domErr)
}

func assertPlanConflictErrorJSON(t *testing.T, domErr *Error) {
	t.Helper()
	encodedZero, err := json.Marshal(domErr)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encodedZero), `"current_version":0`) {
		t.Fatalf("expected explicit current_version:0 in JSON, got %s", encodedZero)
	}
	var decoded Error
	if err := json.Unmarshal(encodedZero, &decoded); err != nil || !decoded.HasCurrentVersion || decoded.CurrentVersion != 0 {
		t.Fatalf("expected round-trip HasCurrentVersion=true CurrentVersion=0, got %+v err=%v", decoded, err)
	}
	encodedNonVersion, err := json.Marshal(Conflict("request is closed"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encodedNonVersion), "current_version") {
		t.Fatalf("non-version conflict must omit current_version, got %s", encodedNonVersion)
	}
}

// Observable failure: comparing depends_on order-sensitively produces false
// diffs when dependencies are only reordered, and nil slices serialize as JSON
// null instead of deterministic empty arrays.
// Coverage gap: no existing test covers DiffRequestPlans.
func TestDiffRequestPlansSetSemanticsAndOrdering(t *testing.T) {
	prev := RequestPlanVersion{
		RequestID: "req-1",
		Version:   1,
		Text:      "Plan v1",
		Cards: []RequestPlanCard{
			{CardID: "card-b", DependsOn: []string{"card-z", "card-a", "card-a"}},
			{CardID: "card-c", DependsOn: []string{"card-a"}},
			{CardID: "card-removed", DependsOn: []string{}},
		},
	}
	curr := RequestPlanVersion{
		RequestID: "req-1",
		Version:   2,
		Text:      "Plan v2",
		Cards: []RequestPlanCard{
			{CardID: "card-added-2", DependsOn: []string{}},
			{CardID: "card-added-1", DependsOn: []string{"card-b"}},
			// Same dependency set as prev (different order, no dup) -> must NOT appear in ChangedDependsOn.
			{CardID: "card-b", DependsOn: []string{"card-a", "card-z"}},
			// Dependency set changed (cleared).
			{CardID: "card-c", DependsOn: nil},
		},
	}

	diff := DiffRequestPlans(prev, curr)
	want := RequestPlanDiff{
		FromVersion:    1,
		ToVersion:      2,
		TextChanged:    true,
		AddedCardIDs:   []string{"card-added-1", "card-added-2"},
		RemovedCardIDs: []string{"card-removed"},
		ChangedDependsOn: []RequestPlanCardDepsChange{
			{CardID: "card-c", Before: []string{"card-a"}, After: []string{}},
		},
	}
	if !reflect.DeepEqual(diff, want) {
		t.Fatalf("diff mismatch:\ngot  %+v\nwant %+v", diff, want)
	}

	// Identical text and card/dependency sets in different order produce an empty non-nil diff.
	same := DiffRequestPlans(
		RequestPlanVersion{
			Version: 2,
			Text:    "Same",
			Cards: []RequestPlanCard{
				{CardID: "card-2", DependsOn: []string{"card-1"}},
				{CardID: "card-1", DependsOn: []string{}},
			},
		},
		RequestPlanVersion{
			Version: 3,
			Text:    "Same",
			Cards: []RequestPlanCard{
				{CardID: "card-1", DependsOn: nil},
				{CardID: "card-2", DependsOn: []string{"card-1", "card-1"}},
			},
		},
	)
	if same.TextChanged || len(same.AddedCardIDs) != 0 || len(same.RemovedCardIDs) != 0 || len(same.ChangedDependsOn) != 0 {
		t.Fatalf("expected no changes for set-equivalent plans, got %+v", same)
	}
	encoded, err := json.Marshal(same)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "null") {
		t.Fatalf("expected non-nil empty arrays in JSON diff, got %s", encoded)
	}
}
