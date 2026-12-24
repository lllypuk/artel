package app

import (
	"testing"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/store"
)

func TestLegacyAgyAutoScope(t *testing.T) {
	const request = "c57d6a00-384a-47c6-82c4-e67ba2ba2873"
	worker := ACPWorkers{AgyAutoRequest: request}
	legacy := acp.Profile{Command: acp.SandboxedAgyCommand("/bin/agy"), Level: &acp.Level{ID: "thought_level", Value: "high"}}
	profile := legacy
	isolated := worker.enableLegacyAgyAuto(request, &profile)
	if !isolated || len(profile.Options) != 1 || profile.Options[0] != (acp.Option{ID: "mode", Value: "auto"}) {
		t.Fatalf("missing auto mode: %+v", profile.Options)
	}
	prior := &store.ACPAssignment{Session: "old", ProfileKey: "profile"}
	if turnPreviousSession(prior, prior.ProfileKey, isolated) != "" || turnPersistedSession("new", isolated) != "" {
		t.Fatal("request-only auto mode must neither load nor save a session")
	}
	if worker.enableLegacyAgyAuto("other", &legacy) || new(ACPWorkers).enableLegacyAgyAuto(request, &legacy) {
		t.Fatal("mode escaped request scope")
	}
	for _, other := range []acp.Profile{
		{Command: []string{"/bin/agy", "acp"}},
		{Command: acp.SandboxedAgyCommand("/bin/other")},
		{Command: legacy.Command, Options: []acp.Option{{ID: "mode", Value: "plan"}}},
		{Command: legacy.Command, Level: &acp.Level{ID: "mode", Value: "default"}},
	} {
		if worker.enableLegacyAgyAuto(request, &other) {
			t.Fatalf("unexpected override of %+v", other)
		}
	}
}
