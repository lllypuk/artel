package app

import (
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestCoordinatorAssignmentPromptIncludesSummaryGuidance(t *testing.T) {
	a := &store.ACPAssignment{
		RequestID:   "981db2a6-dba2-46a9-9295-2d026907590e",
		Participant: domain.Coordinator,
	}
	prompt := assignmentPrompt(a, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant")
	for _, want := range []string{
		"--summary",
		"without --summary",
		"8192 UTF-8 bytes",
		"owner's language",
		"what changed relative to the original goal",
		"how to use the result",
		"what was verified",
		"what limitations remain",
		"what action (if any) is required from the owner",
		"Do not duplicate the exact local revision SHA",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("coordinator prompt missing %q:\n%s", want, prompt)
		}
	}
}
