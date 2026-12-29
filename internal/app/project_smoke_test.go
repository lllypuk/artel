package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func setupSmokeTestEnv(t *testing.T, transport string) (*store.Store, *ACPRuntime, string, string) {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	if err := os.Chmod(dataDir, 0o700); err != nil { // #nosec G302 -- private 0700 test data directory
		t.Fatal(err)
	}
	db, err := store.Open(ctx, filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	projName := "smoke-test"
	resProj, err := New(db).Execute(ctx, uuid.NewV4().String(), "POST", "/v1/projects", Command{
		Action: CreateProject, Name: &projName, RootPath: &repoDir,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	var proj domain.Project
	if err := json.Unmarshal(resProj.Body, &proj); err != nil {
		t.Fatal(err)
	}
	profHome := filepath.Join(t.TempDir(), "pi-home")
	if err := os.MkdirAll(profHome, 0o700); err != nil {
		t.Fatal(err)
	}
	artelctlFake := filepath.Join(t.TempDir(), "artelctl")
	if err := os.WriteFile(artelctlFake, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { // #nosec G306 -- test executable stub
		t.Fatal(err)
	}
	adapterFake := filepath.Join(t.TempDir(), "openma-pi-acp")
	if err := os.WriteFile(adapterFake, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { // #nosec G306 -- test executable stub
		t.Fatal(err)
	}
	devProf := acp.Profile{
		Command:        []string{adapterFake, "--no-delegation"},
		Home:           profHome,
		Model:          "openai-codex/test-model",
		ArtelTransport: transport,
	}
	cfg := acp.Config{
		Artelctl: artelctlFake,
		Projects: map[string]acp.Project{
			proj.ID: {
				Coordinator: devProf,
				Developer:   devProf,
			},
		},
	}
	rt, err := NewACPRuntime(ctx, db, local.Paths{DataDir: dataDir}, "inst-smoke", true, cfg, nil)
	if err != nil {
		t.Fatalf("new acp runtime: %v", err)
	}
	return db, rt, proj.ID, repoDir
}

func TestProjectSmokeMCPRequiresVerifiedNonceAckAndReplaysWithoutSecondRun(t *testing.T) {
	ctx := t.Context()
	db, rt, projID, repoDir := setupSmokeTestEnv(t, acp.ArtelTransportMCP)
	var runs atomic.Int32

	// 1. Adapter finishes with end_turn and text OK, WITHOUT writing verified nonce ack -> mcp_blocked!
	svcBlocked := NewProjectSmokeService(db, rt, nil).WithTimeout(5 * time.Second)
	svcBlocked.runTurn = func(_ context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		runs.Add(1)
		if turn.MCPServer == nil || len(turn.MCPAllowedTools) != 1 || turn.MCPAllowedTools[0] != smokeMCPPingTool {
			t.Fatalf("expected probe-only MCP server with artel_smoke_ping, got %+v tools=%v", turn.MCPServer, turn.MCPAllowedTools)
		}
		if strings.HasPrefix(turn.Workspace, repoDir) {
			t.Fatalf("smoke workspace %s must be outside project repo %s", turn.Workspace, repoDir)
		}
		adName := "pi-acp"
		adVer := "0.1.9"
		endTurn := "end_turn"
		return acp.TurnObservation{SessionInfo: acp.SessionInfo{Adapter: &adName, AdapterVersion: &adVer}, StopReason: &endTurn}, nil
	}

	key1 := uuid.NewV4().String()
	res1, err := svcBlocked.Run(ctx, key1, projID, "developer")
	if err != nil {
		t.Fatalf("smoke run 1: %v", err)
	}
	var rep1 domain.ProjectSmokeReport
	if err := json.Unmarshal(res1.Body, &rep1); err != nil {
		t.Fatal(err)
	}
	if rep1.OK || rep1.Diagnosis != domain.SmokeDiagnosisMCPBlocked || rep1.MCPVerified {
		t.Fatalf("expected mcp_blocked without verified nonce ack, got %+v", rep1)
	}

	// Replay with same key1 MUST NOT invoke runTurn a second time.
	res1Replay, err := svcBlocked.Run(ctx, key1, projID, "developer")
	if err != nil {
		t.Fatalf("smoke replay 1: %v", err)
	}
	if runs.Load() != 1 || string(res1Replay.Body) != string(res1.Body) {
		t.Fatalf("expected single run and identical replay, runs=%d", runs.Load())
	}

	// 2. Adapter writes matching nonce ack -> OK and mcp_verified=true.
	verifySmokeMCPSuccessAndNoSideEffects(t, db, rt, projID, repoDir, &runs)
}

func verifySmokeMCPSuccessAndNoSideEffects(t *testing.T, db *store.Store, rt *ACPRuntime, projID, repoDir string, runs *atomic.Int32) {
	t.Helper()
	ctx := t.Context()
	svcOK := NewProjectSmokeService(db, rt, nil).WithTimeout(5 * time.Second)
	svcOK.runTurn = func(_ context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		runs.Add(1)
		probePath := turn.MCPServer.Args[len(turn.MCPServer.Args)-1]
		raw, err := local.ReadPrivateFile(probePath)
		if err != nil {
			t.Fatalf("read probe file: %v", err)
		}
		var probe smokeMCPProbeFile
		if err := json.Unmarshal(raw, &probe); err != nil {
			t.Fatalf("decode probe: %v", err)
		}
		ackRaw, _ := json.Marshal(smokeMCPAckFile{Marker: smokeMCPAckMarker, Nonce: probe.Nonce})
		if err := local.WritePrivateFile(probe.AckFile, ackRaw, true); err != nil {
			t.Fatalf("write ack: %v", err)
		}
		adName := "pi-acp"
		adVer := "0.1.9"
		endTurn := "end_turn"
		return acp.TurnObservation{SessionInfo: acp.SessionInfo{Adapter: &adName, AdapterVersion: &adVer}, StopReason: &endTurn}, nil
	}
	res2, err := svcOK.Run(ctx, uuid.NewV4().String(), projID, "developer")
	if err != nil {
		t.Fatalf("smoke run 2: %v", err)
	}
	var rep2 domain.ProjectSmokeReport
	if err := json.Unmarshal(res2.Body, &rep2); err != nil {
		t.Fatal(err)
	}
	if !rep2.OK || rep2.Diagnosis != domain.SmokeDiagnosisOK || !rep2.MCPVerified {
		t.Fatalf("expected ok + mcp_verified=true, got %+v", rep2)
	}
	listRaw, err := db.ReadRequest(ctx, store.RequestTarget{Action: "list", Actor: domain.RequestOwner}, store.RequestQuery{ProjectID: projID})
	if err != nil || len(listRaw.(store.RequestPage).Items) != 0 {
		t.Fatalf("smoke must not create work_requests, err=%v", err)
	}
	entries, err := os.ReadDir(repoDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("smoke must not touch project repoDir, entries=%v err=%v", entries, err)
	}
}

func TestProjectSmokeDiagnosesProxyTimeoutAndAuthErrors(t *testing.T) {
	ctx := t.Context()
	db, rt, projID, _ := setupSmokeTestEnv(t, acp.ArtelTransportCLI)

	cases := []struct {
		name     string
		obs      acp.TurnObservation
		runErr   error
		wantDiag domain.ProjectSmokeDiagnosis
	}{
		{
			name:     "proxy_html_error",
			obs:      acp.TurnObservation{FailureKind: acp.FailureRPCError, RPCErrorCategory: acp.RPCErrorCategoryUnexpectedHTMLResponse},
			runErr:   errors.New("rpc error"),
			wantDiag: domain.SmokeDiagnosisProxyError,
		},
		{
			name:     "timeout",
			obs:      acp.TurnObservation{FailureKind: acp.FailureTimeout},
			runErr:   context.DeadlineExceeded,
			wantDiag: domain.SmokeDiagnosisTimeout,
		},
		{
			name:     "auth_session_error",
			obs:      acp.TurnObservation{FailureKind: acp.FailureSession, FailureStage: "session_new"},
			runErr:   errors.New("auth failed"),
			wantDiag: domain.SmokeDiagnosisAuthMissing,
		},
		{
			name:     "model_config_error",
			obs:      acp.TurnObservation{FailureKind: acp.FailureConfig},
			runErr:   errors.New("bad model"),
			wantDiag: domain.SmokeDiagnosisModelUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewProjectSmokeService(db, rt, nil).WithTimeout(5 * time.Second)
			svc.runTurn = func(_ context.Context, _ acp.Turn) (acp.TurnObservation, error) {
				return tc.obs, tc.runErr
			}
			res, err := svc.Run(ctx, uuid.NewV4().String(), projID, "developer")
			if err != nil {
				t.Fatalf("smoke %s: %v", tc.name, err)
			}
			var rep domain.ProjectSmokeReport
			if err := json.Unmarshal(res.Body, &rep); err != nil {
				t.Fatal(err)
			}
			if rep.OK || rep.Diagnosis != tc.wantDiag || rep.NextAction == "" {
				t.Fatalf("%s: got %+v want diag=%s", tc.name, rep, tc.wantDiag)
			}
		})
	}
}

func writeFakeSmokeACPAdapter(t *testing.T, path string) {
	t.Helper()
	script := `#!/usr/bin/env python3
import json, sys
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    req = json.loads(line)
    rid = req.get("id")
    m = req.get("method", "")
    if m == "initialize":
        resp = {"jsonrpc":"2.0","id":rid,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":False},"agentInfo":{"name":"pi-acp","version":"0.1.9"}}}
    elif m == "session/new":
        resp = {"jsonrpc":"2.0","id":rid,"result":{"sessionId":"smoke-sess-1","configOptions":[{"id":"model","category":"model","type":"select","currentValue":"openai-codex/test-model","options":[{"value":"openai-codex/test-model"}]}]}}
    elif m == "session/set_config_option":
        resp = {"jsonrpc":"2.0","id":rid,"result":{"configOptions":[{"id":"model","category":"model","type":"select","currentValue":"openai-codex/test-model","options":[{"value":"openai-codex/test-model"}]}]}}
    elif m == "session/prompt":
        resp = {"jsonrpc":"2.0","id":rid,"result":{"stopReason":"end_turn"}}
    else:
        continue
    sys.stdout.write(json.dumps(resp) + "\n")
    sys.stdout.flush()
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { // #nosec G306 -- test fixture executable
		t.Fatal(err)
	}
}

func TestProjectSmokeRealACPRunWithArtelctlTMPDIRGuardAndDisabledReplay(t *testing.T) {
	ctx := t.Context()
	db, rt, projID, repoDir := setupSmokeTestEnv(t, acp.ArtelTransportCLI)

	// Overwrite the fixture adapter with a real JSON-RPC ACP responder and use REAL acp.Run.
	snap := rt.Snapshot()
	adapterPath := snap.Resolved.Config.Projects[projID].Developer.Command[0]
	writeFakeSmokeACPAdapter(t, adapterPath)

	// 1. Real acp.Run with non-empty Artelctl and normal snapshot MUST succeed (regression for #353).
	svc := NewProjectSmokeService(db, rt, nil).WithTimeout(15 * time.Second)
	key1 := uuid.NewV4().String()
	res1, err := svc.Run(ctx, key1, projID, "developer")
	if err != nil {
		t.Fatalf("real acp.Run smoke failed: %v", err)
	}
	var rep1 domain.ProjectSmokeReport
	if err := json.Unmarshal(res1.Body, &rep1); err != nil {
		t.Fatal(err)
	}
	if !rep1.OK || rep1.Diagnosis != domain.SmokeDiagnosisOK || rep1.AdapterName != "pi" {
		t.Fatalf("expected real acp.Run smoke ok, got %+v", rep1)
	}

	// 2. Replay of completed key1 MUST still succeed even when ACP runtime is disabled/nil (#354).
	disabledSvc := NewProjectSmokeService(db, nil, nil)
	replayRes, err := disabledSvc.Run(ctx, key1, projID, "developer")
	if err != nil || string(replayRes.Body) != string(res1.Body) {
		t.Fatalf("expected completed replay even with nil runtime, got err=%v body=%s", err, replayRes.Body)
	}

	// 3. TMPDIR pointing inside project repo MUST fail closed with config_error (#354).
	t.Setenv("TMPDIR", repoDir)
	resTmp, err := svc.Run(ctx, uuid.NewV4().String(), projID, "developer")
	if err != nil {
		t.Fatalf("TMPDIR=repo smoke error: %v", err)
	}
	var repTmp domain.ProjectSmokeReport
	if err := json.Unmarshal(resTmp.Body, &repTmp); err != nil {
		t.Fatal(err)
	}
	if repTmp.OK || repTmp.Diagnosis != domain.SmokeDiagnosisConfigError {
		t.Fatalf("expected config_error when TMPDIR=repo, got %+v", repTmp)
	}
}

func TestProjectSmokeRejectsSymlinkedHomeIntoCheckout(t *testing.T) {
	ctx := t.Context()
	db, rt, projID, repoDir := setupSmokeTestEnv(t, acp.ArtelTransportCLI)
	profHome := rt.Snapshot().Resolved.Config.Projects[projID].Developer.Home

	// Replace profile HOME with a symlink pointing inside the project repo checkout (#359).
	if err := os.RemoveAll(profHome); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repoDir, profHome); err != nil {
		t.Fatal(err)
	}

	spawned := 0
	svc := NewProjectSmokeService(db, rt, nil)
	svc.runTurn = func(_ context.Context, _ acp.Turn) (acp.TurnObservation, error) {
		spawned++
		return acp.TurnObservation{}, nil
	}
	res, err := svc.Run(ctx, uuid.NewV4().String(), projID, "developer")
	if err != nil {
		t.Fatalf("smoke Run with symlinked HOME: %v", err)
	}
	var rep domain.ProjectSmokeReport
	if err := json.Unmarshal(res.Body, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.OK || rep.Diagnosis != domain.SmokeDiagnosisConfigError || spawned != 0 {
		t.Fatalf("expected config_error with 0 spawns for symlinked HOME, got rep=%+v spawned=%d", rep, spawned)
	}
}

func TestProjectSmokeCleanupPendingKeepsReservationAndTMPDIRDataDirRejected(t *testing.T) {
	ctx := t.Context()
	db, rt, projID, repoDir := setupSmokeTestEnv(t, acp.ArtelTransportCLI)

	// 1. TMPDIR pointing inside daemon DataDir MUST fail closed with config_error.
	t.Setenv("TMPDIR", db.DataDir())
	svc := NewProjectSmokeService(db, rt, nil)
	resData, err := svc.Run(ctx, uuid.NewV4().String(), projID, "developer")
	if err != nil {
		t.Fatalf("TMPDIR=dataDir smoke error: %v", err)
	}
	var repData domain.ProjectSmokeReport
	if err := json.Unmarshal(resData.Body, &repData); err != nil {
		t.Fatal(err)
	}
	if repData.OK || repData.Diagnosis != domain.SmokeDiagnosisConfigError {
		t.Fatalf("expected config_error when TMPDIR=dataDir, got %+v", repData)
	}

	// 1b. Relative TMPDIR resolving inside repo checkout MUST fail closed with config_error.
	t.Chdir(repoDir)
	t.Setenv("TMPDIR", ".")
	resRel, err := svc.Run(ctx, uuid.NewV4().String(), projID, "developer")
	if err != nil {
		t.Fatalf("relative TMPDIR=. inside repo error: %v", err)
	}
	var repRel domain.ProjectSmokeReport
	if err := json.Unmarshal(resRel.Body, &repRel); err != nil {
		t.Fatal(err)
	}
	if repRel.OK || repRel.Diagnosis != domain.SmokeDiagnosisConfigError {
		t.Fatalf("expected config_error when relative TMPDIR=. inside repo, got %+v", repRel)
	}

	// 1c. TMPDIR pointing inside ANOTHER registered project's checkout MUST fail closed with config_error.
	otherRepo := filepath.Join(t.TempDir(), "other-proj")
	if err := os.MkdirAll(otherRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	otherName := "other-registered-proj"
	if _, err := New(db).Execute(ctx, uuid.NewV4().String(), "POST", "/v1/projects", Command{
		Action: CreateProject, Name: &otherName, RootPath: &otherRepo,
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", otherRepo)
	resOther, err := svc.Run(ctx, uuid.NewV4().String(), projID, "developer")
	if err != nil {
		t.Fatalf("TMPDIR=otherRepo smoke error: %v", err)
	}
	var repOther domain.ProjectSmokeReport
	if err := json.Unmarshal(resOther.Body, &repOther); err != nil {
		t.Fatal(err)
	}
	if repOther.OK || repOther.Diagnosis != domain.SmokeDiagnosisConfigError {
		t.Fatalf("expected config_error when TMPDIR=otherRepo, got %+v", repOther)
	}

	// 2. ErrCleanupPending MUST keep reservation in_progress and block a second key (409).
	t.Setenv("TMPDIR", t.TempDir())
	var smokeWS string
	svc.runTurn = func(_ context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		smokeWS = turn.Workspace
		return acp.TurnObservation{}, acp.ErrCleanupPending
	}
	_, err = svc.Run(ctx, uuid.NewV4().String(), projID, "developer")
	assertConflictError(t, err, "ErrCleanupPending keeps reservation active")
	if smokeWS == "" {
		t.Fatal("expected smoke workspace path recorded")
	}
	if _, statErr := os.Stat(smokeWS); statErr != nil {
		t.Fatalf("expected disposable workspace retained during ErrCleanupPending, stat err=%v", statErr)
	}
	t.Cleanup(func() { _ = os.RemoveAll(smokeWS) })
	// Second key MUST fail with 409 because the first reservation is still in_progress!
	_, err2 := svc.Run(ctx, uuid.NewV4().String(), projID, "developer")
	assertConflictError(t, err2, "second smoke key blocked while cleanup pending")
}

func TestProjectSmokeSyncsDuringPostCommitGapAndReturns409ForArchivedOrInvalidBinding(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	if err := os.Chmod(dataDir, 0o700); err != nil { // #nosec G302 -- private 0700 test data directory
		t.Fatal(err)
	}
	db, err := store.Open(ctx, filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	instance, err := db.RequestInstance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	toolsDir := t.TempDir()
	writeStub := func(name string) string {
		p := filepath.Join(toolsDir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { // #nosec G306 -- test executable stub
			t.Fatal(err)
		}
		return p
	}
	homeA := filepath.Join(toolsDir, "home-a")
	homeB := filepath.Join(toolsDir, "home-b")
	for _, d := range []string{homeA, homeB} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	artelctlBin := writeStub("artelctl")
	adapterA := writeStub("adapter-a")
	adapterB := writeStub("adapter-b")
	cfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 30,
		Profiles: map[string]acp.Profile{
			"dev-a": {Command: []string{adapterA}, Home: homeA, Model: "model-a"},
			"dev-b": {Command: []string{adapterB}, Home: homeB, Model: "model-b"},
		},
	}
	paths := local.Paths{DataDir: dataDir, TokenFile: filepath.Join(dataDir, "owner.token")}
	rt, err := NewACPRuntime(ctx, db, paths, instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := NewProjectReadinessWithRuntime(db, paths, instance, rt)
	attSvc := NewProjectAttachmentService(db, rt, readiness, paths, instance, nil)

	repoDir := filepath.Join(t.TempDir(), "repo-smoke-gap")
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runGitForSmokeTest(t, repoDir, "init", "-q")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitForSmokeTest(t, repoDir, "add", "README.md")
	runGitForSmokeTest(t, repoDir, "-c", "user.name=T", "-c", "user.email=t@e.invalid", "commit", "-qm", "init")
	headSHA := strings.TrimSpace(runGitForSmokeTest(t, repoDir, "rev-parse", "HEAD"))

	attRes, err := attSvc.Attach(ctx, uuid.NewV4().String(), "POST", "/v1/projects/attach", AttachProjectRequest{
		Name: "smoke-gap", RootPath: repoDir, ExpectedHead: headSHA,
		Developer: AttachProfileSelection{Name: "dev-a"},
	})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	var att domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(attRes.Body, &att); err != nil {
		t.Fatal(err)
	}

	// Pause UpdateBinding right after SQLite commit and before its RefreshAfterCommit;
	// trigger Smoke inside that gap and verify ONLY newly committed dev-b executes.
	var smokedModel string
	smokeSvc := NewProjectSmokeService(db, rt, nil).WithTimeout(5 * time.Second)
	smokeSvc.runTurn = func(_ context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		smokedModel = turn.Profile.Model
		endTurn := "end_turn"
		return acp.TurnObservation{StopReason: &endTurn}, nil
	}
	attSvc.testHookAfterCommit = func(hookCtx context.Context) error {
		if _, sErr := smokeSvc.Run(hookCtx, uuid.NewV4().String(), att.Project.ID, "developer"); sErr != nil {
			return sErr
		}
		return nil
	}
	if _, err := attSvc.UpdateBinding(ctx, uuid.NewV4().String(), "PATCH", "/v1/projects/"+att.Project.ID+"/binding", att.Project.ID, UpdateProjectBindingRequest{
		ExpectedBindingVersion: 1,
		Developer:              &AttachProfileSelection{Name: "dev-b"},
	}); err != nil {
		t.Fatalf("UpdateBinding with smoke in post-commit gap failed: %v", err)
	}
	if smokedModel != "model-b" {
		t.Fatalf("expected smoke during post-commit gap to run newly committed model-b, got %q", smokedModel)
	}
	assertSmokeBindingVersionPinAndReplay(t, ctx, smokeSvc, att.Project.ID, &smokedModel)

	// Archived project with durable binding MUST return 409 conflict (never 503 daemon_unavailable).
	attSvc.testHookAfterCommit = nil
	archived := true
	if _, err := NewWithRuntime(db, rt).Execute(ctx, uuid.NewV4().String(), "PATCH", "/v1/projects/"+att.Project.ID, Command{
		Action: EditProject, ProjectID: att.Project.ID, ExpectedVersion: att.Project.Version, Archived: &archived,
	}); err != nil {
		t.Fatalf("archive project: %v", err)
	}
	_, archErr := smokeSvc.Run(ctx, uuid.NewV4().String(), att.Project.ID, "developer")
	assertConflictError(t, archErr, "archived project smoke must return 409 conflict, not 503")

	// Unarchive and remove dev-b from catalog -> durable_invalid binding MUST return 409 conflict (never 503).
	archivedFalse := false
	if _, err := NewWithRuntime(db, rt).Execute(ctx, uuid.NewV4().String(), "PATCH", "/v1/projects/"+att.Project.ID, Command{
		Action: EditProject, ProjectID: att.Project.ID, ExpectedVersion: att.Project.Version + 1, Archived: &archivedFalse,
	}); err != nil {
		t.Fatalf("unarchive project: %v", err)
	}
	brokenCfg := acp.CloneConfig(cfg)
	delete(brokenCfg.Profiles, "dev-b")
	rtBroken, err := NewACPRuntime(ctx, db, paths, instance, true, brokenCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	smokeBroken := NewProjectSmokeService(db, rtBroken, nil).WithTimeout(5 * time.Second)
	_, invErr := smokeBroken.Run(ctx, uuid.NewV4().String(), att.Project.ID, "developer")
	assertConflictError(t, invErr, "durable_invalid smoke must return 409 conflict, not 503")
}

func assertSmokeBindingVersionPinAndReplay(t *testing.T, ctx context.Context, smokeSvc *ProjectSmokeService, projID string, smokedModel *string) {
	t.Helper()
	// Smoke pinning stale expected_binding_version=1 when binding is now v2 MUST return 409
	// conflict and launch 0 adapter turns (preventing an unconfirmed paid turn).
	*smokedModel = ""
	_, staleSmokeErr := smokeSvc.RunWithExpectedBindingVersion(ctx, uuid.NewV4().String(), projID, "developer", 1)
	assertConflictError(t, staleSmokeErr, "smoke with stale expected_binding_version must return 409")
	if *smokedModel != "" {
		t.Fatalf("stale expected_binding_version smoke must not spawn adapter, got model=%q", *smokedModel)
	}
	// Fresh smoke with matching expected_binding_version=2 succeeds and replays cleanly even if passed stale version later.
	okKey := uuid.NewV4().String()
	okRes, err := smokeSvc.RunWithExpectedBindingVersion(ctx, okKey, projID, "developer", 2)
	if err != nil || *smokedModel != "model-b" {
		t.Fatalf("expected matching expected_binding_version=2 smoke to succeed, err=%v model=%q", err, *smokedModel)
	}
	*smokedModel = ""
	replayRes, err := smokeSvc.RunWithExpectedBindingVersion(ctx, okKey, projID, "developer", 1)
	if err != nil || string(replayRes.Body) != string(okRes.Body) || *smokedModel != "" {
		t.Fatalf("completed smoke receipt must replay unconditionally without spawning adapter: err=%v model=%q", err, *smokedModel)
	}
}

func runGitForSmokeTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// #nosec G204 -- test git fixture helper invoking git with controlled temporary paths.
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return string(out)
}
