package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
)

func TestInitLiveDefaultsMandatoryRevmuxWhenCatalogHasReviewProfile(t *testing.T) {
	cat := &app.ACPProfileCatalogResponse{
		ACPConfigLoaded: true,
		Profiles:        []acp.SafeRoleProfileSummary{{Name: "dev", Version: strings.Repeat("a", 64)}},
		ReviewProfiles:  []acp.SafeReviewProfileSummary{{Name: "revmux-default", Version: strings.Repeat("b", 64)}},
	}

	// New project without explicit --review-mode defaults to revmux when catalog has a review profile.
	gotDefault := resolveDefaultLiveInitReviewMode(initCLIOptions{reviewMode: string(domain.ReviewModeCoordinator)}, cat, nil)
	if gotDefault != domain.ReviewModeRevmux {
		t.Fatalf("expected default revmux when catalog has review profile, got %q", gotDefault)
	}

	// Explicit --review-mode coordinator opt-out is preserved.
	gotOptOut := resolveDefaultLiveInitReviewMode(initCLIOptions{reviewMode: string(domain.ReviewModeCoordinator), hasReviewMode: true}, cat, nil)
	if gotOptOut != domain.ReviewModeCoordinator {
		t.Fatalf("expected explicit coordinator opt-out preserved, got %q", gotOptOut)
	}

	// Without any review profile in catalog, default stays coordinator.
	emptyCat := &app.ACPProfileCatalogResponse{ACPConfigLoaded: true}
	gotNoProf := resolveDefaultLiveInitReviewMode(initCLIOptions{reviewMode: string(domain.ReviewModeCoordinator)}, emptyCat, nil)
	if gotNoProf != domain.ReviewModeCoordinator {
		t.Fatalf("expected coordinator when no review profile exists, got %q", gotNoProf)
	}

	// Existing project keeps its own review mode when --review-mode is omitted.
	curProj := &initCurrentProjectInfo{Project: app.ProjectSummary{ReviewMode: domain.ReviewModeCoordinator}}
	gotExisting := resolveDefaultLiveInitReviewMode(initCLIOptions{reviewMode: string(domain.ReviewModeCoordinator)}, cat, curProj)
	if gotExisting != domain.ReviewModeCoordinator {
		t.Fatalf("expected existing project review_mode preserved, got %q", gotExisting)
	}

	// Explicit --review-mode on replay MUST NOT be silently overridden by a saved receipt's review_mode.
	savedRevmux := &domain.ProjectAttachmentReceipt{
		Project: domain.Project{ReviewMode: domain.ReviewModeRevmux},
	}
	if got := resolveLiveAttachPayloadReviewMode(initCLIOptions{reviewMode: string(domain.ReviewModeCoordinator), hasReviewMode: true}, cat, nil, savedRevmux); got != domain.ReviewModeCoordinator {
		t.Fatalf("expected explicit --review-mode coordinator to survive replay check (triggering 409 on mismatch), got %q", got)
	}
	// Missing --review-mode on replay restores the saved receipt's review_mode.
	if got := resolveLiveAttachPayloadReviewMode(initCLIOptions{reviewMode: string(domain.ReviewModeCoordinator), hasReviewMode: false}, emptyCat, nil, savedRevmux); got != domain.ReviewModeRevmux {
		t.Fatalf("expected omitted --review-mode on replay to restore saved revmux mode, got %q", got)
	}

	// Verify live CLI preview with running daemon and 1 review profile selects review_mode=revmux.
	env := newUpdateBindingCLIEnv(t)
	repoDir := canonicalProjectTempDir(t)
	_ = initCLIGitRepo(t, repoDir)
	var out, errOut bytes.Buffer
	code := run([]string{
		"init", "--json", "--direct-only", "--root", repoDir,
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("init preview failed: exit=%d stderr=%s stdout=%s", code, errOut.String(), out.String())
	}
	var report initReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode init report: %v\n%s", err, out.String())
	}
	if report.Team.ReviewMode != string(domain.ReviewModeRevmux) || report.Team.ReviewProfile != "revmux" {
		t.Fatalf("expected live init preview to select review_mode=revmux and profile=revmux, got %+v", report.Team)
	}
}
