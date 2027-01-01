package app

import (
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestTaskResultV1PromptsEnforceMinimalDeliverableAndNegativeControl(t *testing.T) {
	coordAssign := &store.ACPAssignment{
		RequestID:       "981db2a6-dba2-46a9-9295-2d026907590e",
		Participant:     domain.Coordinator,
		ProtocolVersion: domain.RequestProtocolTaskResult,
	}
	devAssign := &store.ACPAssignment{
		RequestID:       "981db2a6-dba2-46a9-9295-2d026907590e",
		Participant:     "11111111-1111-4111-8111-111111111111",
		ProtocolVersion: domain.RequestProtocolTaskResult,
	}

	cliCoord := assignmentPrompt(coordAssign, "/usr/bin/artelctl", "https://127.0.0.1:7331", "/tmp/grant")
	mcpCoord := assignmentMCPPrompt(coordAssign)
	for name, prompt := range map[string]string{"cli": cliCoord, "mcp": mcpCoord} {
		for _, mustContain := range []string{
			"task_result_v1",
			"independently acceptable tasks",
			"NEVER split one indivisible feature into separate analysis, code, testing, review",
			"artel/task/<card-id>",
			"never treat a local commit as a published MR",
		} {
			if !strings.Contains(prompt, mustContain) {
				t.Fatalf("%s task_result_v1 coordinator prompt missing %q", name, mustContain)
			}
		}
	}

	cliDev := assignmentPrompt(devAssign, "/usr/bin/artelctl", "https://127.0.0.1:7331", "/tmp/grant")
	mcpDev := assignmentMCPPrompt(devAssign)
	for name, prompt := range map[string]string{"cli": cliDev, "mcp": mcpDev} {
		if !strings.Contains(prompt, "task_result_v1") || !strings.Contains(prompt, "isolated per-task branch") {
			t.Fatalf("%s task_result_v1 developer prompt missing isolated branch guidance: %s", name, prompt)
		}
	}
}
