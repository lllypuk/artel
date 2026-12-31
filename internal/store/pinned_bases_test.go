package store

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func TestPinnedBaseV42ToV43MigrationAndPrecedence(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "artel.sqlite")
	s, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("open fresh: %v", err)
	}
	if _, err := s.db.ExecContext(t.Context(), "DROP TABLE request_profile_overrides; DROP TABLE candidate_commit_intents; DROP TABLE project_smoke_runs; DROP TABLE request_pinned_bases; PRAGMA user_version=42;"); err != nil {
		t.Fatalf("downgrade to v42 fixture: %v", err)
	}
	_ = s.Close()

	s, err = Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("upgrade v42->v43 failed: %v", err)
	}
	defer func() { _ = s.Close() }()
	var ver int
	if err := s.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("user_version=%d want %d err=%v", ver, schemaVersion, err)
	}

	proj := mustCreateProject(t, s, "pin-precedence")
	revA := "1111111111111111111111111111111111111111"
	commonDir := filepath.Join(proj.RootPath, ".git")

	res, err := s.MutateRequestVerified(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:    proj.ID,
		Goal:         "ordinary pinned request",
		ExpectedHead: revA,
	}, &RequestCommitGuard{
		VerifiedCreateBase: &VerifiedCreateBase{
			ProjectID:     proj.ID,
			ProjectRoot:   proj.RootPath,
			BaseRevision:  revA,
			RepoCommonDir: commonDir,
		},
	})
	if err != nil {
		t.Fatalf("create with pinned base: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if req.PinnedBaseRevision != revA {
		t.Fatalf("pinned_base_revision=%q want %q", req.PinnedBaseRevision, revA)
	}

	gotRev, gotCommon, pinned, err := s.RequestPinnedBase(t.Context(), req.ID)
	if err != nil || !pinned || gotRev != revA || gotCommon != commonDir {
		t.Fatalf("RequestPinnedBase ordinary=(%q,%q,%v,%v), want (%q,%q,true,nil)", gotRev, gotCommon, pinned, err, revA, commonDir)
	}
}
