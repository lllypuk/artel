package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mustWriteTestScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- test fixture executable script in private TempDir
	if err := os.Chmod(p, 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestStructuredCheckReportV1EnrichesFailureAndRejectsUnsafeInputs(t *testing.T) {
	ctx := t.Context()
	repoDir, headSHA, _ := setupTwoCommitRepoForPinTest(t)

	// 1. Valid structured v1 report on exit 1 enriches Summary + Findings and propagates to TechOpFinish.
	body := "#!/bin/sh\n" +
		"cat > \"$ARTEL_CHECK_REPORT_FILE\" <<'JSON'\n" +
		`{"version":1,"summary":"2 unit tests failed","failed_cases":[{"name":"TestOrderTotal","category":"unit","message":"expected 100 got 90","reproduce":"go test ./pkg -run TestOrderTotal"},{"name":"TestTaxCap","message":"negative tax"}]}` + "\n" +
		"JSON\n" +
		"echo 'RAW_SECRET_STDOUT_SHOULD_NOT_LEAK'\n" +
		"exit 1\n"
	scriptOKReport := mustWriteTestScript(t, t.TempDir(), "check-fail-report.sh", body)
	fin, err := runIsolatedAcceptanceCheck(ctx, isolatedAcceptanceCheckInput{
		RepoDir:       repoDir,
		RepoCommonDir: filepath.Join(repoDir, ".git"),
		Revision:      headSHA,
		CheckID:       "unit",
		CheckKind:     domain.AcceptanceCheckKindIntegration,
		Profile:       "unit",
		Command:       []string{scriptOKReport},
		Isolation:     acp.DeliveryCheckIsolationExternal,
		Timeout:       15 * time.Second,
	})
	if err != nil {
		t.Fatalf("runIsolatedAcceptanceCheck: %v", err)
	}
	if fin.State != domain.AcceptanceCheckFailed || len(fin.Findings) != 2 {
		t.Fatalf("expected failed with 2 structured findings, got %+v", fin)
	}
	if !strings.Contains(fin.Summary, "TestOrderTotal") || !strings.Contains(fin.Summary, "expected 100 got 90") || strings.Contains(fin.Summary, "RAW_SECRET_STDOUT_SHOULD_NOT_LEAK") {
		t.Fatalf("unexpected structured summary: %q", fin.Summary)
	}
	toFin := mapAcceptanceToTechOpFinish(fin, "unit", strings.Repeat("a", 64), store.TechOpPolicy{})
	if toFin.Status != domain.TechOpStatusFailed || len(toFin.Findings) != 2 || toFin.Findings[0].Title != "[unit] TestOrderTotal" {
		t.Fatalf("expected TechOpFinish to preserve structured findings, got %+v", toFin)
	}

	// 2. Candidate check timeout maps to Unavailable (fail-closed, no automatic developer rework).
	toTimeout := mapAcceptanceToTechOpFinish(store.AcceptanceCheckFinish{
		State:   domain.AcceptanceCheckTimedOut,
		Summary: "check unit timed out after 30s",
	}, "unit", strings.Repeat("a", 64), store.TechOpPolicy{})
	if toTimeout.Status != domain.TechOpStatusUnavailable || toTimeout.ErrorCode != "check_timed_out" {
		t.Fatalf("candidate_check timeout MUST map to unavailable(check_timed_out), got %+v", toTimeout)
	}

	// 3. Exit 0 stays passed even if script wrote into report file.
	scriptPass := mustWriteTestScript(t, t.TempDir(), "check-pass.sh",
		"#!/bin/sh\necho '{\"version\":1,\"failed_cases\":[{\"name\":\"Fake\",\"message\":\"ignored\"}]}' > \"$ARTEL_CHECK_REPORT_FILE\"\nexit 0\n")
	passFin, err := runIsolatedAcceptanceCheck(ctx, isolatedAcceptanceCheckInput{
		RepoDir:       repoDir,
		RepoCommonDir: filepath.Join(repoDir, ".git"),
		Revision:      headSHA,
		CheckID:       "unit",
		CheckKind:     domain.AcceptanceCheckKindIntegration,
		Profile:       "unit",
		Command:       []string{scriptPass},
		Isolation:     acp.DeliveryCheckIsolationExternal,
		Timeout:       15 * time.Second,
	})
	if err != nil || passFin.State != domain.AcceptanceCheckPassed || len(passFin.Findings) != 0 {
		t.Fatalf("exit 0 must remain authoritative passed without findings, got %+v err=%v", passFin, err)
	}

	assertRejectsUnsafeCheckReportsAndBwrapEnv(t, headSHA)
}

func assertRejectsUnsafeCheckReportsAndBwrapEnv(t *testing.T, headSHA string) {
	t.Helper()
	badPayloads := [][]byte{
		[]byte(`not json`),
		[]byte(`{"version":2,"failed_cases":[{"name":"A","message":"m"}]}`),
		[]byte(`{"version":1,"unknown":true,"failed_cases":[{"name":"A","message":"m"}]}`),
		[]byte(`{"version":1,"version":1,"failed_cases":[{"name":"A","message":"m"}]}`),
		[]byte(`{"version":1,"failed_cases":null}`),
		[]byte(`{"version":1,"failed_cases":[{"name":"A","name":"B","message":"m"}]}`),
		[]byte(`{"version":1,"failed_cases":[{"name":"A","message":"bad ` + "\xff" + ` utf8"}]}`),
		[]byte(`{"version":1,"failed_cases":[{"name":"Dup","message":"1"},{"name":"Dup","message":"2"}]}`),
		[]byte(`{"version":1,"failed_cases":[{"name":"Sec","message":"Bearer supersecret"}]}`),
		[]byte(`{"version":1,"failed_cases":[{"name":"Conn","message":"dial postgres://admin:s3cr3t@db.internal:5432/app failed"}]}`),
		[]byte(`{"version":1,"failed_cases":[{"name":"URLTok","message":"GET https://ci.example/run?token=abcd1234 failed"}]}`),
		[]byte(`{"version":1,"failed_cases":[{"name":"APIKey","message":"invalid api_key=sk-1234567890"}]}`),
		[]byte(`{"version":1,"failed_cases":[{"name":"Path","message":"failed at /home/sasha/secret"}]}`),
		[]byte(strings.Repeat("x", acceptanceCheckReportMaxBytes+32)),
	}
	for i, raw := range badPayloads {
		if _, ok := parseStructuredCheckReportV1(raw); ok {
			t.Fatalf("bad payload #%d MUST be rejected fail-closed", i)
		}
	}
	bwrapArgs := buildEmptyRootBwrapCommand(
		acceptanceWrapperBins{useBwrap: true, bwrapBin: "/usr/bin/bwrap", prlimitBin: "/usr/bin/prlimit", selfExe: "/usr/bin/arteld"},
		"/usr/bin/true", nil,
		isolatedAcceptanceCheckInput{Revision: headSHA, CheckID: "unit", CheckKind: domain.AcceptanceCheckKindIntegration, Profile: "unit"},
		acceptanceSandboxDirs{root: "/tmp/r", work: "/tmp/r/work", home: "/tmp/r/home", tmp: "/tmp/r/tmp", tmpDB: "/tmp/r/tmpdb", launch: "/tmp/r/launch", report: "/tmp/r/report"},
		30*time.Second,
	)
	if !slices.Contains(bwrapArgs, "/.artel-report") || !slices.Contains(bwrapArgs, "ARTEL_CHECK_REPORT_FILE") || !slices.Contains(bwrapArgs, "/.artel-report/report.json") {
		t.Fatalf("bwrap args missing isolated report mount/env: %v", bwrapArgs)
	}
	verifyCtx, cancel := context.WithTimeout(t.Context(), DeliveryGroupVerifyTimeout)
	defer cancel()
	for _, want := range []time.Duration{180 * time.Second, 600 * time.Second} {
		got, err := boundedCheckTimeout(verifyCtx, want)
		if err != nil || got != want {
			t.Fatalf("boundedCheckTimeout with DeliveryGroupVerifyTimeout(%v) want %v, got %v err=%v", DeliveryGroupVerifyTimeout, want, got, err)
		}
	}

	// Changed delivery_checks spec after admission MUST fail closed in prepareCandidateCheckTechOp.
	projID := uuid.NewV4().String()
	w := &ACPWorkers{}
	snap := &ACPRuntimeSnapshot{
		DeliveryChecks: map[string]ProjectDeliveryChecks{
			projID: {
				Default: "unit",
				Timeout: 30 * time.Second,
				Checks:  map[string]DeliveryUnitCheckSpec{"unit": {Command: []string{"/usr/bin/true"}, Isolation: acp.DeliveryCheckIsolationExternal}},
			},
		},
	}
	projCfg := acp.Project{DeliveryChecks: &acp.DeliveryChecksConfig{Default: "unit"}}
	claimed := &store.ClaimedTechOp{
		ProjectID: projID,
		Op: domain.RequestTechOp{
			ID:             uuid.NewV4().String(),
			Kind:           domain.TechOpKindCandidateCheck,
			ProfileName:    "unit",
			ProfileVersion: strings.Repeat("0", 64),
		},
	}
	prep, earlyFin, err := w.prepareCandidateCheckTechOp(t.Context(), snap, projCfg, claimed, store.TechOpPolicy{})
	if err != nil || prep != nil || earlyFin == nil || earlyFin.Status != domain.TechOpStatusUnavailable || earlyFin.ErrorCode != "check_profile_changed" {
		t.Fatalf("expected fail-closed check_profile_changed on admission digest drift, got prep=%+v fin=%+v err=%v", prep, earlyFin, err)
	}
}

func TestProjectReadinessLastSmokeReadOnlyAndStaleDetection(t *testing.T) {
	ctx := t.Context()
	h := setupV44AppHarness(t, "", false)
	repoDir, headSHA, _ := setupTwoCommitRepoForPinTest(t)
	receipt := mustAttachV44(t, h, AttachProjectRequest{
		Name:         "Smoke Readiness Repo",
		RootPath:     repoDir,
		ExpectedHead: headSHA,
		Developer:    AttachProfileSelection{Name: "dev"},
	})
	projID := receipt.Project.ID
	rd := NewProjectReadinessWithRuntime(h.db, h.paths, "inst-smoke-rd", h.rt)

	rep0, err := rd.Check(ctx, projID)
	if err != nil {
		t.Fatal(err)
	}
	if rep0.LastSmoke != nil {
		t.Fatalf("expected nil LastSmoke before any smoke run, got %+v", rep0.LastSmoke)
	}

	mustCompleteDeveloperSmokeV071(t, h.db, projID, rep0.Configured.DeveloperProfile)
	rep1, err := rd.Check(ctx, projID)
	if err != nil {
		t.Fatal(err)
	}
	if rep1.Ready != rep0.Ready {
		t.Fatalf("last_smoke must never alter ready flag: before=%v after=%v", rep0.Ready, rep1.Ready)
	}
	assertFreshCompletedDeveloperSmoke(t, rep1.LastSmoke)

	// Unloaded ACP runtime MUST mark completed smoke stale even without a new smoke run.
	rdNoACP := NewProjectReadinessWithRuntime(h.db, h.paths, "inst-smoke-rd", nil)
	repNoACP, err := rdNoACP.Check(ctx, projID)
	if err != nil {
		t.Fatal(err)
	}
	if repNoACP.LastSmoke == nil || repNoACP.LastSmoke.Developer == nil || !repNoACP.LastSmoke.Developer.Stale {
		t.Fatalf("expected stale=true when ACP config is unloaded, got %+v", repNoACP.LastSmoke)
	}

	// Drifted/invalid durable binding MUST mark smoke stale AND redact profile identifiers.
	assertStaleAndRedactedOnInvalidBindingV071(t, rep1.LastSmoke.Developer)

	// Subsequent unknown smoke run (e.g. crash/restart) MUST surface as state=unknown, stale=true.
	key2 := uuid.NewV4().String()
	if _, err := h.db.ReserveProjectSmokeRun(ctx, key2, projID, "developer"); err != nil {
		t.Fatal(err)
	}
	if err := h.db.MarkProjectSmokeRunUnknown(ctx, key2); err != nil {
		t.Fatal(err)
	}
	rep2, err := rd.Check(ctx, projID)
	if err != nil {
		t.Fatal(err)
	}
	if rep2.LastSmoke == nil || rep2.LastSmoke.Developer == nil || rep2.LastSmoke.Developer.State != "unknown" || !rep2.LastSmoke.Developer.Stale || rep2.LastSmoke.Developer.OK != nil {
		t.Fatalf("expected unknown smoke run to surface honestly without hiding behind prior pass, got %+v", rep2.LastSmoke)
	}
}

func assertStaleAndRedactedOnInvalidBindingV071(t *testing.T, fresh *RoleSmokeSummary) {
	t.Helper()
	rec := store.ProjectSmokeHistoryRecord{
		Role:  "developer",
		State: "completed",
		Report: &domain.ProjectSmokeReport{
			Role:           "developer",
			ProfileName:    fresh.ProfileName,
			ProfileVersion: fresh.ProfileVersion,
			OK:             true,
			Diagnosis:      domain.SmokeDiagnosisOK,
		},
	}
	cfgInvalid := ProjectConfiguredSummary{
		ACPConfigLoaded:      true,
		ACPProjectConfigured: true,
		BindingSource:        BindingSourceDurableInvalid,
	}
	gotInvalid := mapRoleSmokeSummary(rec, cfgInvalid, "developer")
	if gotInvalid == nil || !gotInvalid.Stale || gotInvalid.ProfileName != "" || gotInvalid.ProfileVersion != "" {
		t.Fatalf("expected invalid durable binding to mark smoke stale and omit profile identifiers, got %+v", gotInvalid)
	}
	cfgRemovedRole := ProjectConfiguredSummary{
		ACPConfigLoaded:      true,
		ACPProjectConfigured: true,
		BindingSource:        BindingSourceDurable,
	}
	gotRemoved := mapRoleSmokeSummary(rec, cfgRemovedRole, "developer")
	if gotRemoved == nil || !gotRemoved.Stale {
		t.Fatalf("expected removed role profile to mark smoke stale, got %+v", gotRemoved)
	}
}

func mustCompleteDeveloperSmokeV071(t *testing.T, db *store.Store, projID string, ref *domain.ProfileRef) {
	t.Helper()
	ctx := t.Context()
	key1 := uuid.NewV4().String()
	if _, err := db.ReserveProjectSmokeRun(ctx, key1, projID, "developer"); err != nil {
		t.Fatal(err)
	}
	smokeBody, _ := json.Marshal(domain.ProjectSmokeReport{
		ProjectID:      projID,
		Role:           "developer",
		ProfileName:    ref.Name,
		ProfileVersion: ref.Version,
		AdapterName:    "agy",
		AdapterVersion: "1.6.4",
		Transport:      "mcp",
		OK:             true,
		Diagnosis:      domain.SmokeDiagnosisOK,
		MCPVerified:    true,
		DurationMS:     1420,
		Message:        "ok",
	})
	if err := db.CompleteProjectSmokeRun(ctx, key1, 200, smokeBody); err != nil {
		t.Fatal(err)
	}
}

func assertFreshCompletedDeveloperSmoke(t *testing.T, ls *ProjectLastSmokeSummary) {
	t.Helper()
	if ls == nil || ls.Developer == nil || ls.Developer.State != "completed" || ls.Developer.Stale {
		t.Fatalf("expected fresh completed developer smoke, got %+v", ls)
	}
	if ls.Developer.OK == nil || !*ls.Developer.OK || ls.Developer.AdapterName != "agy" || ls.Developer.MCPVerified == nil || !*ls.Developer.MCPVerified {
		t.Fatalf("unexpected developer smoke details: %+v", ls.Developer)
	}
}
