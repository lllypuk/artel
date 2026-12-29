package store

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func seedAttachedProjectForBindingUpdate(t *testing.T, s *Store) (domain.Project, domain.ProjectACPBinding, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "repo")
	headSHA := strings.Repeat("a", 40)
	coordRef := domain.ProfileRef{Name: "coord", Version: strings.Repeat("1", 64)}
	devRef := domain.ProfileRef{Name: "dev", Version: strings.Repeat("2", 64)}
	res, replayed, err := s.AttachProject(t.Context(), Mutation{
		Key: uuid.NewV4().String(), Method: http.MethodPost, Path: "/v1/projects/attach", Hash: "attach-seed",
	}, AttachProjectInput{
		Name:         "demo",
		ReviewMode:   domain.ReviewModeCoordinator,
		HeadRevision: headSHA,
		Binding: domain.ProjectACPBinding{
			CanonicalRoot:         root,
			RepoCommonDir:         filepath.Join(root, ".git"),
			ObjectFormat:          "sha1",
			Coordinator:           coordRef,
			Developer:             devRef,
			MaxConcurrentRequests: 1,
		},
	})
	if err != nil || replayed || res.Status != http.StatusCreated {
		t.Fatalf("AttachProject seed failed: status=%d replayed=%v err=%v", res.Status, replayed, err)
	}
	var receipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(res.Body, &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt.Project, receipt.Binding, headSHA
}

func openBindingUpdateTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestUpdateProjectACPBindingAtomicReplayAndGuards(t *testing.T) {
	s := openBindingUpdateTestStore(t)
	proj, binding, headSHA := seedAttachedProjectForBindingUpdate(t, s)
	revRef := domain.ProfileRef{Name: "revmux", Version: strings.Repeat("3", 64)}
	chkRef := domain.ProfileRef{Name: "checks", Version: strings.Repeat("4", 64)}
	revmuxMode := domain.ReviewModeRevmux

	// Changing review_mode without expected_project_version fails closed.
	nextBinding := binding
	nextBinding.Review = &revRef
	nextBinding.DeliveryChecks = &chkRef
	if _, _, err := s.UpdateProjectACPBinding(t.Context(), Mutation{
		Key: uuid.NewV4().String(), Method: http.MethodPatch, Path: "/v1/projects/" + proj.ID + "/binding", Hash: "h-no-proj-ver",
	}, UpdateProjectACPBindingInput{
		ProjectID: proj.ID, ExpectedBindingVersion: 1, ReviewMode: &revmuxMode, Binding: nextBinding, HeadRevision: headSHA,
	}); err == nil {
		t.Fatal("accepted review_mode change without expected_project_version")
	}

	// review_mode=revmux without review profile fails closed.
	if _, _, err := s.UpdateProjectACPBinding(t.Context(), Mutation{
		Key: uuid.NewV4().String(), Method: http.MethodPatch, Path: "/v1/projects/" + proj.ID + "/binding", Hash: "h-no-rev",
	}, UpdateProjectACPBindingInput{
		ProjectID: proj.ID, ExpectedBindingVersion: 1, ExpectedProjectVersion: proj.Version, ReviewMode: &revmuxMode, Binding: binding, HeadRevision: headSHA,
	}); err == nil {
		t.Fatal("accepted review_mode=revmux without review profile")
	}

	// Atomic upgrade coordinator -> revmux + review + delivery_checks.
	mUpd := Mutation{
		Key: uuid.NewV4().String(), Method: http.MethodPatch, Path: "/v1/projects/" + proj.ID + "/binding", Hash: "h-upd-ok",
	}
	inUpd := UpdateProjectACPBindingInput{
		ProjectID:                 proj.ID,
		ExpectedBindingVersion:    1,
		ExpectedProjectVersion:    proj.Version,
		ReviewMode:                &revmuxMode,
		Binding:                   nextBinding,
		HeadRevision:              headSHA,
		AllowedDeliveryCheckNames: map[string]bool{"unit": true},
	}
	res1, replayed1, err := s.UpdateProjectACPBinding(t.Context(), mUpd, inUpd)
	if err != nil || replayed1 || res1.Status != http.StatusOK {
		t.Fatalf("UpdateProjectACPBinding failed: status=%d replayed=%v err=%v", res1.Status, replayed1, err)
	}
	var receipt domain.ProjectBindingUpdateReceipt
	if err := json.Unmarshal(res1.Body, &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Binding.Version != 2 || receipt.Project.Version != 2 || receipt.Project.ReviewMode != domain.ReviewModeRevmux {
		t.Fatalf("unexpected updated receipt: %+v", receipt)
	}
	if receipt.Binding.Review == nil || receipt.Binding.Review.Name != "revmux" || receipt.Binding.DeliveryChecks == nil || receipt.Binding.DeliveryChecks.Name != "checks" {
		t.Fatalf("profiles not persisted: %+v", receipt.Binding)
	}

	// Exact idempotent replay returns saved receipt without bumping version.
	res2, replayed2, err := s.UpdateProjectACPBinding(t.Context(), mUpd, inUpd)
	if err != nil || !replayed2 || string(res2.Body) != string(res1.Body) {
		t.Fatalf("replay mismatch: replayed=%v err=%v", replayed2, err)
	}

	// Stale expected_binding_version rejected.
	if _, _, err := s.UpdateProjectACPBinding(t.Context(), Mutation{
		Key: uuid.NewV4().String(), Method: http.MethodPatch, Path: "/v1/projects/" + proj.ID + "/binding", Hash: "h-stale",
	}, inUpd); err == nil {
		t.Fatal("accepted stale expected_binding_version")
	}

	assertUpdateBindingAcceptanceChecksGuards(t, s, receipt, headSHA)
}

func assertUpdateBindingAcceptanceChecksGuards(t *testing.T, s *Store, receipt domain.ProjectBindingUpdateReceipt, headSHA string) {
	t.Helper()
	proj := receipt.Project
	proj.AcceptanceChecks = []domain.AcceptanceCheckSpec{{ID: "c1", Kind: domain.AcceptanceCheckKindArtifact, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit"}}
	if err := s.dbExecForTest(t, proj); err != nil {
		t.Fatal(err)
	}
	cleared := receipt.Binding
	cleared.DeliveryChecks = nil
	if _, _, err := s.UpdateProjectACPBinding(t.Context(), Mutation{
		Key: uuid.NewV4().String(), Method: http.MethodPatch, Path: "/v1/projects/" + proj.ID + "/binding", Hash: "h-clear-chk",
	}, UpdateProjectACPBindingInput{
		ProjectID: proj.ID, ExpectedBindingVersion: 2, Binding: cleared, HeadRevision: headSHA,
	}); err == nil {
		t.Fatal("allowed clearing delivery_checks while acceptance_checks require unit")
	}
	if _, _, err := s.UpdateProjectACPBinding(t.Context(), Mutation{
		Key: uuid.NewV4().String(), Method: http.MethodPatch, Path: "/v1/projects/" + proj.ID + "/binding", Hash: "h-missing-prof",
	}, UpdateProjectACPBindingInput{
		ProjectID: proj.ID, ExpectedBindingVersion: 2, Binding: receipt.Binding, HeadRevision: headSHA, AllowedDeliveryCheckNames: map[string]bool{"other": true},
	}); err == nil {
		t.Fatal("allowed switching delivery_checks without required acceptance check profile")
	}
}

func (s *Store) dbExecForTest(t *testing.T, proj domain.Project) error {
	t.Helper()
	raw, err := json.Marshal(proj)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(t.Context(), "UPDATE projects SET record=? WHERE id=?", string(raw), proj.ID)
	return err
}

func TestUpdateProjectACPBindingRejectsActiveSmokeAndTechOpsAndAllowsUpgradeAttach(t *testing.T) {
	s := openBindingUpdateTestStore(t)
	proj, binding, headSHA := seedAttachedProjectForBindingUpdate(t, s)

	// Active smoke run blocks UpdateProjectACPBinding.
	smokeKey := uuid.NewV4().String()
	if _, err := s.ReserveProjectSmokeRun(t.Context(), smokeKey, proj.ID, "developer"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.UpdateProjectACPBinding(t.Context(), Mutation{
		Key: uuid.NewV4().String(), Method: http.MethodPatch, Path: "/v1/projects/" + proj.ID + "/binding", Hash: "h-smoke",
	}, UpdateProjectACPBindingInput{
		ProjectID: proj.ID, ExpectedBindingVersion: 1, Binding: binding, HeadRevision: headSHA,
	}); err == nil {
		t.Fatal("allowed binding update during active smoke run")
	}
	if err := s.CompleteProjectSmokeRun(t.Context(), smokeKey, http.StatusOK, []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	// Completed smoke no longer blocks update.
	if res, _, err := s.UpdateProjectACPBinding(t.Context(), Mutation{
		Key: uuid.NewV4().String(), Method: http.MethodPatch, Path: "/v1/projects/" + proj.ID + "/binding", Hash: "h-after-smoke",
	}, UpdateProjectACPBindingInput{
		ProjectID: proj.ID, ExpectedBindingVersion: 1, Binding: binding, HeadRevision: headSHA,
	}); err != nil || res.Status != http.StatusOK {
		t.Fatalf("expected update after smoke completion to succeed, got status=%d err=%v", res.Status, err)
	}

	// Unilateral upgrade coordinator -> revmux during AttachProject on existing unbound project.
	existingProj, _ := seed(t, s)
	revRef := domain.ProfileRef{Name: "revmux", Version: strings.Repeat("5", 64)}
	devRef := domain.ProfileRef{Name: "dev", Version: strings.Repeat("6", 64)}
	resUpg, replayed, err := s.AttachProject(t.Context(), Mutation{
		Key: uuid.NewV4().String(), Method: http.MethodPost, Path: "/v1/projects/attach", Hash: "h-upgrade-attach",
	}, AttachProjectInput{
		ExistingProjectID:      existingProj.ID,
		ExpectedProjectVersion: existingProj.Version,
		ReviewMode:             domain.ReviewModeRevmux,
		UpgradeReviewMode:      true,
		HeadRevision:           headSHA,
		Binding: domain.ProjectACPBinding{
			CanonicalRoot:         existingProj.RootPath,
			RepoCommonDir:         filepath.Join(existingProj.RootPath, ".git"),
			ObjectFormat:          "sha1",
			Developer:             devRef,
			Review:                &revRef,
			MaxConcurrentRequests: 1,
		},
	})
	if err != nil || replayed || resUpg.Status != http.StatusCreated {
		t.Fatalf("AttachProject upgrade_review_mode failed: status=%d replayed=%v err=%v", resUpg.Status, replayed, err)
	}
	var upgReceipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(resUpg.Body, &upgReceipt); err != nil {
		t.Fatal(err)
	}
	if upgReceipt.Project.ReviewMode != domain.ReviewModeRevmux || upgReceipt.Project.Version != existingProj.Version+1 {
		t.Fatalf("expected upgraded project revmux v+1, got %+v", upgReceipt.Project)
	}
	_ = time.Now()
}
