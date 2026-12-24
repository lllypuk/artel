package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func (e *epicCLIEnv) goalCommand(project string, want int, args ...string) string {
	e.t.Helper()
	var out, stderr bytes.Buffer
	argv := append([]string{"epic-goals"}, args...)
	argv = append(argv, "--project", project, "--endpoint", e.endpoint, "--token-file", e.tokenPath)
	if code := run(argv, &out, &stderr); code != want {
		e.t.Fatalf("%s exit %d: %s %s", args[0], code, out.String(), stderr.String())
	}
	if want != 0 {
		return stderr.String()
	}
	return out.String()
}

func TestEpicGoalsCLIApprovalRestart(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	e := newEpicCLIEnv(t)
	p := e.createProject("roles").ID
	other := e.createProject("foreign").ID
	g := mustUnmarshalJSON[domain.EpicGoal](t, e.goalCommand(p, 0, "create", "--brief", "Revoke role", "--epic-key", "access"))
	file := filepath.Join(e.home, "proposal.json")
	propose := func(version int) {
		data := fmt.Sprintf(`{"expected_version":%d,"goal":"immediate revocation","boundaries":["local"],
 "criteria":[{"id":"deny","description":"deny access","required":true,"check":"try old session"}],
 "delivery_scope":[{"key":"roles","title":"Change role","criteria_ids":["deny"]},
 {"key":"cache","title":"Invalidate cache","criteria_ids":["deny"],"depends_on":["roles"]}]}`, version)
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		e.goalCommand(p, 0, "propose", "--goal", g.ID, "--file", file)
	}
	view := func() domain.EpicGoalView {
		return mustUnmarshalJSON[domain.EpicGoalView](t, e.goalCommand(p, 0, "show", "--goal", g.ID))
	}
	for i, kind := range []string{"changes_requested", "deferred", "rejected"} {
		propose(i)
		e.goalCommand(p, 0, "decide", "--goal", g.ID, "--expected-version", fmt.Sprint(i+1), "--decision", kind, "--comment", "keep existing sessions covered")
		if len(view().Requests) != 0 {
			t.Fatal("unapproved work created")
		}
	}
	propose(3)
	e.goalCommand(p, 1, "decide", "--goal", g.ID, "--expected-version", "3", "--decision", "approved")
	key := uuid.NewV4().String()
	args := []string{"decide", "--goal", g.ID, "--expected-version", "4", "--decision", "approved", "--request-id", key}
	e.goalCommand(other, 1, args...)
	if v := view(); len(v.Requests) != 0 || len(v.Decisions) != 3 || v.Versions[3].Diff.FromVersion != 3 {
		t.Fatalf("unexpected history: %+v", v)
	}
	receipt := e.loseEpicApproval(p, key, args)
	e.restartDaemon()
	replay := e.goalCommand(p, 0, args...)
	if strings.TrimSpace(replay) != strings.TrimSpace(receipt) {
		t.Fatal("approval receipt changed")
	}
	v := view()
	if len(v.Requests) != 2 || len(v.Decisions) != 4 || len(v.Decisions[3].Requests) != 2 {
		t.Fatalf("approval replay duplicated or lost work: %+v", v)
	}
	e.goalCommand(p, 1, "decide", "--goal", g.ID, "--expected-version", "4", "--decision", "rejected")
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", filepath.Join(e.home, "agent.grant"))
	e.goalCommand(p, 1, args...)
}

// Drop the response only after the actual protected API has committed it.
func (e *epicCLIEnv) loseEpicApproval(project, key string, args []string) string {
	e.t.Helper()
	replies := make(chan string, 1)
	server := localtest.NewServer(e.t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		r.Host = e.server.Listener.Addr().String()
		rec := httptest.NewRecorder()
		e.server.Config.Handler.ServeHTTP(rec, r)
		if rec.Code != 200 {
			e.t.Errorf("approval status %d: %s", rec.Code, rec.Body.String())
		}
		replies <- rec.Body.String()
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()
	e.endpoint = server.URL
	msg := e.goalCommand(project, 1, args...)
	if !strings.Contains(msg, key) {
		e.t.Fatal("lost response did not expose retry key")
	}
	select {
	case body := <-replies:
		return body
	default:
		e.t.Fatal("approval did not reach daemon")
		return ""
	}
}

func TestEpicGoalsCLIUsageStreams(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "no-owner-fallback")
	for _, args := range [][]string{
		{}, {"bogus"}, {"bogus", "--help"}, {"bogus", "--goal", uuid.NewV4().String(), "--project", uuid.NewV4().String()},
		{"create", "--unknown"}, {"decide", "--expected-version", "not-a-number"},
		{"research", "--project", uuid.NewV4().String(), "--goal", uuid.NewV4().String()},
		{"research", "--project", uuid.NewV4().String(), "--goal", uuid.NewV4().String(), "--expected-version", "-1"},
		{"research", "--project", uuid.NewV4().String(), "--goal", uuid.NewV4().String(), "--expected-version", "0", "--base-sha", strings.Repeat("a", 40)},
	} {
		var out, stderr bytes.Buffer
		code := run(append([]string{"epic-goals"}, args...), &out, &stderr)
		if code != 2 || out.Len() != 0 || stderr.Len() == 0 {
			t.Errorf("%v returned %d stdout=%q stderr=%q", args, code, out.String(), stderr.String())
		}
	}
	for _, args := range [][]string{{"--help"}, {"-h"}, {"create", "--help"}, {"decide", "-h"}, {"propose", "--help"}, {"research", "--help"}, {"show", "--help"}} {
		var out, stderr bytes.Buffer
		code := run(append([]string{"epic-goals"}, args...), &out, &stderr)
		if code != 0 || out.Len() == 0 || stderr.Len() != 0 {
			t.Errorf("%v returned %d stdout=%q stderr=%q", args, code, out.String(), stderr.String())
		}
	}
}

func TestEpicGoalsCLILargePages(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	e := newEpicCLIEnv(t)
	project := e.createProject("pages").ID
	g := mustUnmarshalJSON[domain.EpicGoal](t, e.goalCommand(project, 0, "create", "--brief", "Large history"))
	const count = 22
	var bounds []string
	for i := range 50 {
		bounds = append(bounds, fmt.Sprintf("%02d", i)+strings.Repeat("a", 4094))
	}
	var items []domain.EpicGoalDeliveryItem
	for i := range count {
		items = append(items, domain.EpicGoalDeliveryItem{Key: fmt.Sprintf("item-%d", i), Title: "Role", CriteriaIDs: []string{"access"}})
	}
	in := store.ReviseEpicGoalVersionInput{ProjectID: project, Goal: "Access", Boundaries: bounds, Criteria: []domain.EpicGoalCriterion{{ID: "access", Description: "roles", Check: "deny", Required: true}}, DeliveryScope: items}
	for i := range count {
		in.ExpectedVersion = int64(i)
		if _, err := e.store.ReviseEpicGoalVersion(t.Context(), domain.RequestOwner, g.ID, uuid.NewV4().String(), in); err != nil {
			t.Fatal(err)
		}
	}
	e.goalCommand(project, 0, "decide", "--goal", g.ID, "--expected-version", fmt.Sprint(count), "--decision", "approved")
	page := mustUnmarshalJSON[domain.EpicGoalView](t, e.goalCommand(project, 0, "show", "--goal", g.ID))
	if page.NextAfter == "" || page.Goal.CurrentVersion != count || len(page.Decisions) != 0 {
		t.Fatal("missing history cursor or wrong current version")
	}
	tail := mustUnmarshalJSON[domain.EpicGoalView](t, e.goalCommand(project, 0, "show", "--goal", g.ID, "--after", page.NextAfter))
	versions := slices.Concat(page.Versions, tail.Versions)
	if len(versions) != count || tail.NextAfter != "" || len(tail.Decisions) != 1 || tail.Decisions[0].GoalVersion != count {
		t.Fatal("incomplete proposal or decision history")
	}
	for i, v := range versions {
		if v.Version != int64(i+1) {
			t.Fatalf("version gap at %d", i)
		}
	}
	raw, _ := e.runOwner(0, "list", "--project", project, "--limit", "50")
	list := mustUnmarshalJSON[store.RequestPage](t, raw)
	if list.NextAfter == 0 {
		t.Fatal("missing request cursor")
	}
	raw, _ = e.runOwner(0, "list", "--project", project, "--limit", "50", "--after", fmt.Sprint(list.NextAfter))
	rest := mustUnmarshalJSON[store.RequestPage](t, raw)
	requests := slices.Concat(list.Items, rest.Items)
	if rest.NextAfter != 0 || len(requests) != count {
		t.Fatal("incomplete request list")
	}
	for i, data := range requests {
		req := mustUnmarshalJSON[domain.Request](t, string(data))
		if req.EpicWork == nil || req.EpicWork.Item.Key != items[i].Key {
			t.Fatalf("missing request %d", i)
		}
	}
}

func TestEpicGoalsCLIStaticActorVersions(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	e := newEpicCLIEnv(t)
	project := e.createProject("manual").ID
	g := mustUnmarshalJSON[domain.EpicGoal](t, e.goalCommand(project, 0, "create", "--brief", "Manual roles"))
	approve := func(version int64) string {
		t.Helper()
		in := store.ReviseEpicGoalVersionInput{ProjectID: project, ExpectedVersion: version - 1, Goal: fmt.Sprintf("access v%d", version), Boundaries: []string{"local"}, Criteria: []domain.EpicGoalCriterion{{ID: "access", Description: "roles", Check: "deny", Required: true}}, DeliveryScope: []domain.EpicGoalDeliveryItem{{Key: "roles", Title: "Roles", CriteriaIDs: []string{"access"}}}}
		if _, err := e.store.ReviseEpicGoalVersion(t.Context(), domain.RequestOwner, g.ID, uuid.NewV4().String(), in); err != nil {
			t.Fatal(err)
		}
		raw := e.goalCommand(project, 0, "decide", "--goal", g.ID, "--expected-version", fmt.Sprint(version), "--decision", "approved")
		return mustUnmarshalJSON[domain.EpicGoalDecision](t, raw).Requests[0].RequestID
	}
	req := approve(1)
	credential := func(actor string) string {
		file := filepath.Join(e.home, "private", actor+".grant")
		e.runOwner(0, "credential", "--request", req, "--participant", actor, "--output", file)
		return file
	}
	coord := credential(domain.Coordinator)
	e.runAgent(coord, 1, "start")
	raw, _ := e.runAgent(coord, 0, "start", "--expected-epic-version", "1")
	started := mustUnmarshalJSON[domain.Request](t, raw)
	raw, _ = e.runAgent(coord, 0, "add-card", "--expected-epic-version", "1", "--title", "Roles")
	card := mustUnmarshalJSON[domain.RequestCard](t, raw)
	dev := credential(card.ID)
	e.runAgent(dev, 0, "move", "--card", card.ID, "--expected-epic-version", "1", "--state", "development", "--expected-version", "1")
	oldRev := commitCLIFile(t, started.Workspace.Path, "roles", "first", "roles v1")
	if approve(2) != req {
		t.Fatal("request changed")
	}
	plan := []string{"save-plan", "--expected-version", "0", "--card", card.ID, "--text", "old plan"}
	move := []string{"move", "--card", card.ID, "--expected-version", "2", "--state", "review", "--revision", oldRev}
	for _, flags := range [][]string{nil, {"--expected-epic-version", "1"}} {
		for grant, args := range map[string][]string{coord: plan, dev: move} {
			_, stderr := e.runAgent(grant, 1, slices.Concat(args, flags)...)
			if !strings.Contains(stderr, "409") {
				t.Fatalf("expected version conflict: %s", stderr)
			}
		}
	}
	raw, _ = e.runAgent(coord, 0, "plan")
	if mustUnmarshalJSON[domain.RequestPlanView](t, raw).Current != nil {
		t.Fatal("stale plan saved")
	}
	raw, _ = e.runAgent(dev, 0, "card", "--card", card.ID)
	if c := mustUnmarshalJSON[domain.RequestCard](t, raw); c.Version != 2 || c.Revision != "" || c.State != "development" {
		t.Fatalf("stale submission saved: %+v", c)
	}
	newRev := commitCLIFile(t, started.Workspace.Path, "roles", "revised", "roles v2")
	plan[len(plan)-1] = "updated plan"
	move[len(move)-1] = newRev
	for grant, args := range map[string][]string{coord: plan, dev: move} {
		args = append(args, "--expected-epic-version", "2", "--request-id", uuid.NewV4().String())
		receipt, _ := e.runAgent(grant, 0, args...)
		replay, _ := e.runAgent(grant, 0, args...)
		if receipt != replay {
			t.Fatal("same version replay did not return original receipt")
		}
		if grant == coord && mustUnmarshalJSON[domain.RequestPlanVersion](t, receipt).EpicGoalVersion != 2 {
			t.Fatal("plan lacks current pin")
		}
		if grant == dev && mustUnmarshalJSON[domain.RequestCard](t, receipt).Revision != newRev {
			t.Fatal("wrong submission")
		}
	}
}

func (e *epicCLIEnv) restartDaemonForResearch(projectID string, acpLoaded bool, probe func() error) {
	e.t.Helper()
	e.stopDaemon()
	s, err := store.Open(e.t.Context(), e.dbPath)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := s.RecoverACP(e.t.Context()); err != nil {
		_ = s.Close()
		e.t.Fatal(err)
	}
	instance, err := s.RequestInstance(e.t.Context())
	if err != nil {
		_ = s.Close()
		e.t.Fatal(err)
	}
	paths := local.Paths{DataDir: filepath.Dir(e.dbPath), TokenFile: e.tokenPath}
	var cfg acp.Config
	if acpLoaded {
		resHome := filepath.Join(e.t.TempDir(), "res-home")
		if err := local.EnsurePrivateDir(resHome); err != nil {
			_ = s.Close()
			e.t.Fatal(err)
		}
		resPolicy := filepath.Join(resHome, "policy.toml")
		if err := local.WritePrivateFile(resPolicy, []byte("synthetic research policy"), false); err != nil {
			_ = s.Close()
			e.t.Fatal(err)
		}
		cfg = acp.Config{
			Artelctl: "/usr/bin/true",
			Projects: map[string]acp.Project{
				projectID: {
					Coordinator: acp.Profile{Command: []string{"/usr/bin/true"}, Home: e.t.TempDir(), Model: "coord-model"},
					Developer:   acp.Profile{Command: []string{"/usr/bin/true"}, Home: e.t.TempDir(), Model: "dev-model"},
					Research: &acp.ResearchConfig{
						Mode:           acp.ResearchNative,
						TrustedAdapter: true,
						Profile:        &acp.Profile{Command: []string{"/usr/bin/true"}, Home: resHome, Model: "research-model"},
						SandboxOption:  &acp.Option{ID: "mode", Value: "native-safe"},
						PolicyFile:     resPolicy,
					},
				},
			},
		}
	}
	readiness := app.NewProjectReadiness(s, paths, instance, acpLoaded, cfg)
	workspaces := app.NewRequestWorkspaces(s, paths.DataDir, app.WorkspaceForbiddenRoots(paths, instance, cfg)...)
	mux := api.New(e.t.Context(), s,
		api.WithRequestWorkspaces(workspaces),
		api.WithProjectReadiness(readiness),
		api.WithResearchSupervisionProbe(probe),
	)
	srv := localtest.NewServer(e.t, api.Protect(e.ownerToken, "", mux))
	host := strings.TrimPrefix(srv.URL, "https://")
	srv.Config.Handler = api.Protect(e.ownerToken, host, mux)
	e.store = s
	e.server = srv
	e.endpoint = srv.URL
}

// TestEpicGoalsCLIResearchReplayRestartAndManualFallback verifies explicit
// --expected-version 0 vs omitted flag, transport-loss retry key output,
// replay after HEAD shift and restart without ACP/isolation, failure and
// explicit retry with a new key, and intact manual 2A workflow without ACP.
func TestEpicGoalsCLIResearchReplayRestartAndManualFallback(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	e := newEpicCLIEnv(t)
	proj := e.createProject("research-cli")
	g := mustUnmarshalJSON[domain.EpicGoal](t, e.goalCommand(proj.ID, 0, "create", "--brief", "Pre-upgrade style goal brief"))

	// Omitted --expected-version fails usage with exit 2; explicit 0 is distinct.
	e.goalCommand(proj.ID, 2, "research", "--goal", g.ID)
	// Without ACP config, research fails cleanly (exit 1) while manual 2A propose remains intact.
	e.goalCommand(proj.ID, 1, "research", "--goal", g.ID, "--expected-version", "0")
	manualGoal := mustUnmarshalJSON[domain.EpicGoal](t, e.goalCommand(proj.ID, 0, "create", "--brief", "Manual path without ACP"))
	propFile := filepath.Join(e.home, "manual-prop.json")
	if err := os.WriteFile(propFile, []byte(`{"expected_version":0,"goal":"Manual v1","boundaries":["local"],"criteria":[{"id":"c1","description":"d","required":true,"check":"ok"}],"delivery_scope":[{"key":"i1","title":"I1","criteria_ids":["c1"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	e.goalCommand(proj.ID, 0, "propose", "--goal", manualGoal.ID, "--file", propFile)

	// Enable ACP coordinator + isolation and enqueue with transport-loss simulation.
	e.restartDaemonForResearch(proj.ID, true, func() error { return nil })
	key1 := uuid.NewV4().String()
	args1 := []string{"research", "--goal", g.ID, "--expected-version", "0", "--request-id", key1}
	receipt := e.loseEpicApproval(proj.ID, key1, args1)
	firstAttempt := mustUnmarshalJSON[domain.EpicResearchAttempt](t, receipt)
	if firstAttempt.State != domain.EpicResearchQueued || firstAttempt.ExpectedVersion != 0 || firstAttempt.BaseSHA == "" {
		t.Fatalf("unexpected initial research receipt: %+v", firstAttempt)
	}

	// Advance HEAD and restart WITHOUT ACP and WITH unavailable supervision: exact replay must still succeed.
	newSHA := commitCLIFile(t, proj.RootPath, "next.txt", "v2", "advance head")
	e.restartDaemonForResearch(proj.ID, false, func() error { return acp.ErrResearchSupervisionUnavailable })
	replayRaw := e.goalCommand(proj.ID, 0, args1...)
	if strings.TrimSpace(replayRaw) != strings.TrimSpace(receipt) {
		t.Fatalf("research replay changed receipt:\nwant: %s\ngot:  %s", receipt, replayRaw)
	}
	view := mustUnmarshalJSON[domain.EpicGoalView](t, e.goalCommand(proj.ID, 0, "show", "--goal", g.ID))
	if view.Research == nil || view.Research.AttemptID != firstAttempt.AttemptID || view.Research.BaseSHA != firstAttempt.BaseSHA {
		t.Fatalf("show view lost pinned research attempt: %+v", view.Research)
	}

	// Fail the previous attempt (reconcile without ACP -> failed), restore ACP, and retry with a new key.
	if err := e.store.ReconcileUnservicedEpicResearch(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	e.restartDaemonForResearch(proj.ID, true, func() error { return nil })
	key2 := uuid.NewV4().String()
	retryRaw := e.goalCommand(proj.ID, 0, "research", "--goal", g.ID, "--expected-version", "0", "--request-id", key2)
	secondAttempt := mustUnmarshalJSON[domain.EpicResearchAttempt](t, retryRaw)
	if secondAttempt.AttemptID == firstAttempt.AttemptID || secondAttempt.BaseSHA != newSHA {
		t.Fatalf("new key did not create fresh attempt at new HEAD %s: %+v", newSHA, secondAttempt)
	}
	// Agent credential file must never be permitted to enqueue or replay research.
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", filepath.Join(e.home, "agent.grant"))
	e.goalCommand(proj.ID, 1, args1...)

	// Research CLI client timeout matches WorkspaceTimeout + 10s (100s) like sibling workspace commands.
	if got := epicGoalClientTimeout("research"); got != app.WorkspaceTimeout+10*time.Second {
		t.Fatalf("epicGoalClientTimeout(research) = %v, want %v", got, app.WorkspaceTimeout+10*time.Second)
	}
	for _, other := range []string{"create", "propose", "show", "decide"} {
		if got := epicGoalClientTimeout(other); got != projectDefaultClientTimeout {
			t.Fatalf("epicGoalClientTimeout(%q) = %v, want %v", other, got, projectDefaultClientTimeout)
		}
	}
}
