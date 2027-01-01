package app_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
	_ "modernc.org/sqlite"
)

type handoffWorkerFixture struct {
	f           *fixture
	p           domain.Project
	baseSHA     string
	w           app.ACPWorkers
	scenarioDir string
	reqID       string
	wtDir       string
}

func setupHandoffWorker(t *testing.T, scenario, cli string) handoffWorkerFixture {
	t.Helper()
	f, p, baseSHA := setupGitACPFixture(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("../acp/testdata/agent.py")
	if err != nil {
		t.Fatal(err)
	}
	scenarioDir := t.TempDir()
	// #nosec G302 -- Private scenario directory must be 0700 for grant file validation.
	if err := os.Chmod(scenarioDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(scenarioDir, "config.json")
	raw, err := json.Marshal(map[string]string{"scenario": scenario, "dir": scenarioDir})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	command := []string{python, script, "handoff-e2e", "", configPath}
	coord := acp.Profile{Command: append([]string(nil), command...), Home: t.TempDir(), Model: "gpt-6.2-astra", Level: &acp.Level{ID: "reasoning_effort", Value: "high"}}
	dev := acp.Profile{Command: append([]string(nil), command...), Home: t.TempDir(), Model: "gemini-pro-orchestrator-neon"}
	const owner = "private-fixture-owner"
	t.Setenv("ARTEL_OWNER_TOKEN", owner)
	dataDir := filepath.Dir(f.path)
	tokenFile := filepath.Join(t.TempDir(), "owner.token")
	workspaces := app.NewRequestWorkspaces(f.s, dataDir, tokenFile, cli, coord.Home, dev.Home)
	record := serveACPFixture(t, cli, f.s, owner, api.New(t.Context(), f.s, api.WithRequestWorkspaces(workspaces)))
	w := app.ACPWorkers{
		Config:     acp.Config{Artelctl: cli, TurnTimeoutSeconds: 30, Projects: map[string]acp.Project{p.ID: {Coordinator: coord, Developer: dev}}},
		Database:   f.s,
		Paths:      local.Paths{DataDir: dataDir, TokenFile: tokenFile},
		OwnerToken: owner,
		Endpoint:   record.Endpoint,
		Daemon:     record,
		Workspaces: workspaces,
	}
	created, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{ProjectID: p.ID, Goal: "Handoff recovery " + scenario, ProtocolVersion: domain.RequestProtocolReviewFlow})
	if err != nil {
		t.Fatal(err)
	}
	reqID := decode[domain.Request](t, created).ID
	return handoffWorkerFixture{
		f:           f,
		p:           p,
		baseSHA:     baseSHA,
		w:           w,
		scenarioDir: scenarioDir,
		reqID:       reqID,
		wtDir:       requestWorktreePath(w, reqID),
	}
}

func startHandoffWorker(t *testing.T, w app.ACPWorkers) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx); close(done) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func handoffDBExec(t *testing.T, path, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(), "PRAGMA busy_timeout=5000"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("sql %q: %v", query, err)
	}
}

func handoffDBCount(t *testing.T, path, query string, args ...any) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(), "PRAGMA busy_timeout=5000"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&count); err != nil {
		t.Fatalf("sql count %q: %v", query, err)
	}
	return count
}

func handoffDBQuery(t *testing.T, path, query string, args ...any) string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(), "PRAGMA busy_timeout=5000"); err != nil {
		t.Fatal(err)
	}
	var out string
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&out); err != nil {
		t.Fatalf("sql query %q: %v", query, err)
	}
	return out
}

func handoffChannelMessages(t *testing.T, s *store.Store, reqID string) []domain.ChannelMessage {
	t.Helper()
	val, err := s.ReadRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "channel", RequestID: reqID,
	}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	items := val.(store.RequestPage).Items
	msgs := make([]domain.ChannelMessage, 0, len(items))
	for _, raw := range items {
		var msg domain.ChannelMessage
		if err := json.Unmarshal([]byte(raw), &msg); err != nil {
			t.Fatal(err)
		}
		msgs = append(msgs, msg)
	}
	return msgs
}

func handoffWorkBlockedCount(t *testing.T, s *store.Store, reqID string) int {
	t.Helper()
	page, err := s.RequestEvents(t.Context(), store.RequestEventQuery{RequestID: reqID, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, ev := range page.Events {
		if ev.Kind == domain.RequestEventWorkBlocked {
			count++
		}
	}
	return count
}

func handoffArteldNotices(t *testing.T, s *store.Store, reqID string) []domain.ChannelMessage {
	t.Helper()
	var out []domain.ChannelMessage
	for _, msg := range handoffChannelMessages(t, s, reqID) {
		if msg.Author == "arteld" && msg.Recipient == domain.RequestOwner {
			out = append(out, msg)
		}
	}
	return out
}

func handoffNotifications(t *testing.T, s *store.Store, reqID string) int {
	t.Helper()
	page, err := s.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqID, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return len(page.Notifications)
}

func handoffServerFactMessages(t *testing.T, s *store.Store, reqID string) []domain.ChannelMessage {
	t.Helper()
	var out []domain.ChannelMessage
	for _, msg := range handoffChannelMessages(t, s, reqID) {
		if msg.Recipient == domain.Coordinator && msg.Author != domain.Coordinator && msg.Author != domain.RequestOwner &&
			strings.HasPrefix(msg.Text, "Server-side handoff recovery:") {
			out = append(out, msg)
		}
	}
	return out
}

func waitHandoffFile(t *testing.T, path string) {
	t.Helper()
	acpEventually(t, func() bool {
		_, err := os.Stat(path)
		return err == nil
	})
}

func touchHandoffFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("release\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func handoffSideEffectCount(t *testing.T, scenarioDir string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(scenarioDir, "side-effects")) // #nosec G304 -- Temp test scenario directory.
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(string(raw)))
}

func assertHandoffMainRepoUntouched(t *testing.T, h handoffWorkerFixture) {
	t.Helper()
	assertMainRepoUntouched(t, h.p.RootPath, h.baseSHA)
}

func handoffRequireCount(t *testing.T, path, query string, want int, args ...any) {
	t.Helper()
	if got := handoffDBCount(t, path, query, args...); got != want {
		t.Fatalf("query %q = %d, want %d", query, got, want)
	}
}

func assertHandoffSuccessTurns(t *testing.T, turns []store.ACPTurn) {
	t.Helper()
	if len(turns) != 3 || turns[0].Role != domain.Coordinator || turns[1].Role != "developer" || turns[2].Role != domain.Coordinator {
		t.Fatalf("unexpected turn roles: %+v", turns)
	}
	dev := turns[1]
	if dev.CardID == nil || dev.Outcome == nil || *dev.Outcome != "completed" || dev.HandedOff != 1 || dev.Blocked {
		t.Fatalf("unexpected developer turn: %+v", dev)
	}
}

func assertHandoffServerFactMessage(t *testing.T, h handoffWorkerFixture, cardID, head string) domain.ChannelMessage {
	t.Helper()
	facts := handoffServerFactMessages(t, h.f.s, h.reqID)
	if len(facts) != 1 {
		t.Fatalf("server fact messages = %d, want 1: %+v", len(facts), facts)
	}
	wantText := fmt.Sprintf("Server-side handoff recovery: developer %s ended its turn without a handoff after moving its card from planned to development. Verified HEAD revision at finish: %s. Inspect existing card, channel, workspace, and existing results before deciding the next step.", cardID, head)
	if facts[0].Author != cardID || facts[0].Recipient != domain.Coordinator || facts[0].Text != wantText {
		t.Fatalf("unexpected server fact message: %+v want text %q", facts[0], wantText)
	}
	for _, forbidden := range []string{"tests passed", "fake-fact", "injected-marker", h.scenarioDir, "touch "} {
		if strings.Contains(facts[0].Text, forbidden) {
			t.Fatalf("server fact message leaked %q: %q", forbidden, facts[0].Text)
		}
	}
	if _, err := os.Stat(filepath.Join(h.scenarioDir, "injected-marker")); !os.IsNotExist(err) {
		t.Fatalf("injected command marker unexpectedly exists: %v", err)
	}
	return facts[0]
}

func assertHandoffNoBlockSideEffects(t *testing.T, h handoffWorkerFixture) {
	t.Helper()
	if notices := handoffArteldNotices(t, h.f.s, h.reqID); len(notices) != 0 {
		t.Fatalf("unexpected block notices: %+v", notices)
	}
	if count := handoffWorkBlockedCount(t, h.f.s, h.reqID); count != 0 {
		t.Fatalf("work_blocked events = %d, want 0", count)
	}
	if count := handoffNotifications(t, h.f.s, h.reqID); count != 0 {
		t.Fatalf("notifications = %d, want 0", count)
	}
}

func assertHandoffFactDurableRecords(t *testing.T, h handoffWorkerFixture, cardID, head string, msg domain.ChannelMessage) {
	t.Helper()
	handoffRequireCount(t, h.f.path, "SELECT count(*) FROM mutation_receipts WHERE method='ACP' AND path='handoff_fact' AND status=200", 1)
	handoffRequireCount(t, h.f.path, "SELECT count(*) FROM acp_handoff_fact_messages WHERE request_id=?", 1, h.reqID)
	bodyRaw := handoffDBQuery(t, h.f.path, "SELECT body FROM mutation_receipts WHERE method='ACP' AND path='handoff_fact'")
	var receipt map[string]string
	if err := json.Unmarshal([]byte(bodyRaw), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt["operation"] != "handoff_fact" || receipt["request_id"] != h.reqID || receipt["participant"] != cardID ||
		receipt["message_id"] != msg.ID || receipt["start_head"] != h.baseSHA || receipt["head_revision"] != head {
		t.Fatalf("unexpected handoff fact receipt body: %+v", receipt)
	}
	handoffRequireCount(t, h.f.path, "SELECT count(*) FROM acp_turn_starts WHERE request_id=? AND participant=? AND branch=? AND start_head=?",
		1, h.reqID, cardID, store.RequestWorkspaceBranchPrefix+h.reqID, h.baseSHA)
}

func assertHandoffSuccessAccessAndCounter(t *testing.T, h handoffWorkerFixture, cli, instance string) {
	t.Helper()
	ownerReplies := 0
	for _, msg := range handoffChannelMessages(t, h.f.s, h.reqID) {
		if msg.Author == domain.Coordinator && msg.Recipient == domain.RequestOwner && msg.Text == "Coordinator inspected server handoff fact." {
			ownerReplies++
		}
	}
	if ownerReplies != 1 {
		t.Fatalf("coordinator follow-up owner replies = %d, want 1", ownerReplies)
	}
	if got := handoffSideEffectCount(t, h.scenarioDir); got != 1 {
		t.Fatalf("side effect counter = %d, want 1", got)
	}
	grantPath := filepath.Join(h.scenarioDir, "saved-developer.grant")
	// #nosec G204 -- Fixed local fixture CLI and temp grant path.
	cmd := exec.CommandContext(t.Context(), cli, "requests", "show", "--endpoint", h.w.Endpoint, "--agent-file", grantPath)
	out, runErr := cmd.CombinedOutput()
	if runErr == nil || !strings.Contains(string(out), "HTTP 401") {
		t.Fatalf("old developer grant must return HTTP 401, err=%v out=%s", runErr, string(out))
	}
	entries, err := os.ReadDir(app.GrantDirectory(h.w.Paths.DataDir, instance))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".grant") {
			t.Fatalf("unexpected live grant after single developer turn: %s", entry.Name())
		}
	}
}

func assertHandoffRestartNoDuplicates(t *testing.T, h handoffWorkerFixture, stop func()) {
	t.Helper()
	stop()
	syncSeen := make(chan struct{}, 1)
	restoreSync := app.SetPoolSuperviseSyncHookForTest(func(ctx context.Context) {
		select {
		case syncSeen <- struct{}{}:
		default:
		}
	}, nil)
	defer restoreSync()
	claimAttempt := make(chan string, 1)
	restoreClaim := app.SetPoolBeforeClaimAfterInspectHookForTest(func(ctx context.Context, projectID string) {
		select {
		case claimAttempt <- projectID:
		default:
		}
	})
	defer restoreClaim()
	stopRestart := startHandoffWorker(t, h.w)
	select {
	case <-syncSeen:
	case <-time.After(15 * time.Second):
		t.Fatal("restarted worker did not reach supervisor sync")
	}
	select {
	case projectID := <-claimAttempt:
		t.Fatalf("restarted worker unexpectedly attempted new claim on %s", projectID)
	case <-time.After(150 * time.Millisecond):
	}
	stopRestart()
	if count := len(handoffServerFactMessages(t, h.f.s, h.reqID)); count != 1 {
		t.Fatalf("server fact messages after restart = %d, want 1", count)
	}
	handoffRequireCount(t, h.f.path, "SELECT count(*) FROM mutation_receipts WHERE method='ACP' AND path='handoff_fact'", 1)
	handoffRequireCount(t, h.f.path, "SELECT count(*) FROM acp_turns WHERE request_id=?", 3, h.reqID)
	if got := handoffSideEffectCount(t, h.scenarioDir); got != 1 {
		t.Fatalf("side effect counter after restart = %d, want 1", got)
	}
}

// Observable failure: a verified developer end_turn with a claim-scoped move to
// development and a clean descendant commit could omit the single fixed server
// handoff fact, duplicate messages/receipts/turns/wakes, echo model text or
// commands, mutate the card, issue a new grant, or fail to keep the old grant
// rejected.
func TestHandoffRecoveryWorkerPublishesSingleServerFact(t *testing.T) {
	cli := buildFixtureCLI(t)
	h := setupHandoffWorker(t, "success", cli)
	instance, err := h.f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.s.PutNotificationBinding(t.Context(), h.reqID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	stop := startHandoffWorker(t, h.w)
	turns := waitForClosedTurns(t, h.f.s, h.reqID, 3)
	assertHandoffSuccessTurns(t, turns)
	cardID := *turns[1].CardID
	head := gitFixtureCmd(t, h.wtDir, "rev-parse", "HEAD")
	if head == h.baseSHA {
		t.Fatal("developer turn did not advance HEAD")
	}
	msg := assertHandoffServerFactMessage(t, h, cardID, head)
	assertHandoffNoBlockSideEffects(t, h)
	assertHandoffFactDurableRecords(t, h, cardID, head, msg)
	assertHandoffSuccessAccessAndCounter(t, h, cli, instance)
	assertHandoffMainRepoUntouched(t, h)
	assertHandoffRestartNoDuplicates(t, h, stop)
	assertHandoffMainRepoUntouched(t, h)
}

// Observable failure: expected supervisor teardown of an adapter still alive
// after end_turn could be mistaken for a spontaneous nonzero exit and veto the
// positive server-side handoff path.
func TestHandoffRecoveryWorkerSupervisorTeardownAllowsPositivePath(t *testing.T) {
	cli := buildFixtureCLI(t)
	h := setupHandoffWorker(t, "adapter_survives_end_turn", cli)
	startHandoffWorker(t, h.w)
	turns := waitForClosedTurns(t, h.f.s, h.reqID, 3)
	assertHandoffSuccessTurns(t, turns)
	cardID := *turns[1].CardID
	head := gitFixtureCmd(t, h.wtDir, "rev-parse", "HEAD")
	if head == h.baseSHA {
		t.Fatal("developer turn did not advance HEAD")
	}
	msg := assertHandoffServerFactMessage(t, h, cardID, head)
	assertHandoffNoBlockSideEffects(t, h)
	assertHandoffFactDurableRecords(t, h, cardID, head, msg)
	assertHandoffMainRepoUntouched(t, h)
}

// releaseHandoffFallbackPreviousSession waits for the coordinator's initial
// turn to pause after creating the developer assignment, seeds a prior
// developer session so the first developer turn attempts session/load, then
// releases the coordinator.
func releaseHandoffFallbackPreviousSession(t *testing.T, h handoffWorkerFixture) {
	t.Helper()
	waitHandoffFile(t, filepath.Join(h.scenarioDir, "ready"))
	defer touchHandoffFile(t, filepath.Join(h.scenarioDir, "release"))
	if count := handoffDBCount(t, h.f.path,
		"SELECT count(*) FROM acp_assignments WHERE request_id=? AND participant!='coordinator'", h.reqID); count != 1 {
		t.Fatalf("developer assignments = %d, want 1", count)
	}
	participant := handoffDBQuery(t, h.f.path,
		"SELECT participant FROM acp_assignments WHERE request_id=? AND participant!='coordinator'", h.reqID)
	workspace := handoffDBQuery(t, h.f.path, "SELECT workspace FROM acp_request_queue WHERE request_id=?", h.reqID)
	if participant == "" || workspace == "" {
		t.Fatal("missing developer assignment participant or workspace")
	}
	dev := h.w.Config.Projects[h.p.ID].Developer
	handoffDBExec(t, h.f.path,
		"UPDATE acp_assignments SET session=?, profile_key=? WHERE request_id=? AND participant=?",
		participant+"-prev", dev.Key(workspace), h.reqID, participant)
}

// Observable failure: a session/load response with malformed configOptions
// ([1], ["bad"], [{"id":1}]) passed the observer's nonempty-array check,
// confirmed the discarded session, and differed from the client's typed
// decode, which fell back to session/new. Without clearing the stale session
// attribution, failed tool updates of the active replacement session were
// skipped as foreign and recovery published a server fact despite the failure.
func TestHandoffRecoveryWorkerMalformedLoadFallback(t *testing.T) {
	cli := buildFixtureCLI(t)
	t.Run("clean fallback keeps positive path", func(t *testing.T) {
		h := setupHandoffWorker(t, "fallback_bad_config_clean", cli)
		startHandoffWorker(t, h.w)
		releaseHandoffFallbackPreviousSession(t, h)
		turns := waitForClosedTurns(t, h.f.s, h.reqID, 3)
		assertHandoffSuccessTurns(t, turns)
		cardID := *turns[1].CardID
		head := gitFixtureCmd(t, h.wtDir, "rev-parse", "HEAD")
		assertHandoffServerFactMessage(t, h, cardID, head)
		assertHandoffNoBlockSideEffects(t, h)
	})
	for _, tc := range []struct{ scenario, option string }{
		{"fallback_bad_config_number", "[1]"},
		{"fallback_bad_config_string", `["bad"]`},
		{"fallback_bad_config_object", `[{"id":1}]`},
	} {
		t.Run("malformed config "+tc.option, func(t *testing.T) {
			h := setupHandoffWorker(t, tc.scenario, cli)
			startHandoffWorker(t, h.w)
			releaseHandoffFallbackPreviousSession(t, h)
			turns := assertHandoffOldBlock(t, h)
			finishHandoffManualContinuation(t, h, *turns[1].CardID)
			assertHandoffMainRepoUntouched(t, h)
		})
	}
}

func handoffRunningDeveloper(t *testing.T, h handoffWorkerFixture) string {
	t.Helper()
	return handoffDBQuery(t, h.f.path,
		"SELECT participant FROM acp_assignments WHERE request_id=? AND participant!='coordinator' AND phase='running'", h.reqID)
}

func handoffRequestWorkspaceRow(t *testing.T, h handoffWorkerFixture, column string) string {
	t.Helper()
	switch column {
	case "repo_common_dir", "project_root":
		return handoffDBQuery(t, h.f.path, "SELECT "+column+" FROM request_workspaces WHERE request_id=?", h.reqID)
	default:
		t.Fatalf("unsupported workspace column %q", column)
		return ""
	}
}

func assertHandoffOldBlock(t *testing.T, h handoffWorkerFixture) []store.ACPTurn {
	t.Helper()
	turns := waitForClosedTurns(t, h.f.s, h.reqID, 2)
	if turns[0].Role != domain.Coordinator || turns[1].Role != "developer" {
		t.Fatalf("unexpected negative turn roles: %+v", turns)
	}
	dev := turns[1]
	if dev.CardID == nil || !dev.Blocked || dev.HandedOff != 0 {
		t.Fatalf("developer turn must end in the old block: %+v", dev)
	}
	if facts := handoffServerFactMessages(t, h.f.s, h.reqID); len(facts) != 0 {
		t.Fatalf("unexpected server handoff fact messages: %+v", facts)
	}
	if count := handoffDBCount(t, h.f.path, "SELECT count(*) FROM acp_handoff_fact_messages WHERE request_id=?", h.reqID); count != 0 {
		t.Fatalf("handoff fact markers = %d, want 0", count)
	}
	if count := handoffDBCount(t, h.f.path, "SELECT count(*) FROM mutation_receipts WHERE method='ACP' AND path='handoff_fact'"); count != 0 {
		t.Fatalf("handoff fact receipts = %d, want 0", count)
	}
	notices := handoffArteldNotices(t, h.f.s, h.reqID)
	if len(notices) != 1 || !strings.Contains(notices[0].Text, "blocked:") {
		t.Fatalf("expected one visible old block notice, got %+v", notices)
	}
	if count := handoffWorkBlockedCount(t, h.f.s, h.reqID); count != 1 {
		t.Fatalf("work_blocked events = %d, want 1", count)
	}
	return turns
}

func finishHandoffManualContinuation(t *testing.T, h handoffWorkerFixture, cardID string) {
	t.Helper()
	if _, err := h.f.s.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: h.reqID, Actor: domain.RequestOwner, Action: "message",
	}, uuid.NewV4().String(), store.RequestInput{Recipient: cardID, Text: "Owner manual continuation"}); err != nil {
		t.Fatalf("owner manual unblock message: %v", err)
	}
	turns := waitForClosedTurns(t, h.f.s, h.reqID, 3)
	last := turns[2]
	if last.Role != "developer" || last.Blocked {
		t.Fatalf("manual continuation turn = %+v, want clean developer turn", last)
	}
	if last.Outcome == nil || *last.Outcome != "completed" || last.HandedOff != 1 {
		t.Fatalf("manual continuation outcome = %+v, want completed/handed_off=1", last)
	}
	if facts := handoffServerFactMessages(t, h.f.s, h.reqID); len(facts) != 0 {
		t.Fatalf("manual continuation published a server fact: %+v", facts)
	}
	if notices := handoffArteldNotices(t, h.f.s, h.reqID); len(notices) != 1 {
		t.Fatalf("manual continuation changed block notices: %+v", notices)
	}
	if count := handoffWorkBlockedCount(t, h.f.s, h.reqID); count != 1 {
		t.Fatalf("manual continuation work_blocked events = %d, want 1", count)
	}
}

// Observable failure: permission denial, missing receipt/transition, foreign
// or non-development cards, changed cards, dirty trees, unsafe filters,
// missing/rolled-back commits, lost tip locks, owner intervention, closed
// requests, active reviews, binding changes, missing end_turn and prompt errors
// could publish a server fact or suppress the single old block; manual owner
// continuation must remain usable without duplicates.
type handoffNegativeCase struct {
	name     string
	scenario string
	pause    bool
	act      func(t *testing.T, h handoffWorkerFixture) func()
}

func runHandoffNegativeCases(t *testing.T, cases []handoffNegativeCase) {
	t.Helper()
	cli := buildFixtureCLI(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := setupHandoffWorker(t, tc.scenario, cli)
			startHandoffWorker(t, h.w)
			var restore func()
			if tc.pause {
				waitHandoffFile(t, filepath.Join(h.scenarioDir, "ready"))
				if tc.act != nil {
					restore = tc.act(t, h)
				}
				touchHandoffFile(t, filepath.Join(h.scenarioDir, "release"))
			}
			turns := assertHandoffOldBlock(t, h)
			if restore != nil {
				restore()
			}
			if tc.scenario == "dirty_start" {
				if count := handoffDBCount(t, h.f.path, "SELECT count(*) FROM acp_turn_starts WHERE request_id=?", h.reqID); count != 0 {
					t.Fatalf("dirty start tree must not record a turn start snapshot, got %d", count)
				}
			}
			if tc.scenario == "dirty_tree" {
				if _, err := os.Stat(filepath.Join(h.wtDir, "dirty-after-commit.txt")); err != nil {
					t.Fatalf("dirty worktree file was cleaned: %v", err)
				}
			}
			finishHandoffManualContinuation(t, h, *turns[1].CardID)
			assertHandoffMainRepoUntouched(t, h)
		})
	}
}

func TestHandoffRecoveryWorkerRejectsPermissionAndToolFailures(t *testing.T) {
	runHandoffNegativeCases(t, []handoffNegativeCase{
		{name: "permission_denied", scenario: "permission_denied"},
		{name: "permission_casefold", scenario: "permission_casefold"},
		{name: "tool_failure", scenario: "tool_failure"},
		{name: "tool_failure_casefold", scenario: "tool_failure_casefold"},
	})
}

func TestHandoffRecoveryWorkerRejectsAdapterExitAndSignals(t *testing.T) {
	runHandoffNegativeCases(t, []handoffNegativeCase{
		{name: "adapter_exit_nonzero", scenario: "adapter_exit_nonzero"},
		{name: "adapter_abort", scenario: "adapter_abort"},
		{name: "adapter_sigkill", scenario: "adapter_sigkill"},
		{name: "adapter_sigpipe", scenario: "adapter_sigpipe"},
	})
}

func TestHandoffRecoveryWorkerRejectsStopTransitionAndCardMismatch(t *testing.T) {
	runHandoffNegativeCases(t, []handoffNegativeCase{
		{name: "ambiguous_stop", scenario: "ambiguous_stop"},
		{name: "no_transition", scenario: "no_transition"},
		{name: "foreign_card", scenario: "foreign_card"},
		{name: "end_turn_missing", scenario: "end_turn_missing"},
		{name: "prompt_error", scenario: "prompt_error"},
	})
}

func TestHandoffRecoveryWorkerRejectsDirtyTreesAndRollback(t *testing.T) {
	runHandoffNegativeCases(t, []handoffNegativeCase{
		{name: "dirty_start", scenario: "dirty_start"},
		{name: "dirty_tree", scenario: "dirty_tree"},
		{name: "no_commit_rollback", scenario: "no_commit_rollback"},
	})
}

func TestHandoffRecoveryWorkerRejectsMidTurnCardFilterAndLockDrift(t *testing.T) {
	runHandoffNegativeCases(t, []handoffNegativeCase{
		{name: "card_changed", scenario: "card_changed", pause: true, act: func(t *testing.T, h handoffWorkerFixture) func() {
			cardID := handoffRunningDeveloper(t, h)
			handoffDBExec(t, h.f.path, `UPDATE request_cards SET record=json_set(record,'$.version',json_extract(record,'$.version')+1) WHERE request_id=? AND id=?`, h.reqID, cardID)
			return func() {}
		}},
		{name: "unsafe_filter", scenario: "unsafe_filter", pause: true, act: func(t *testing.T, h handoffWorkerFixture) func() {
			marker := filepath.Join(h.scenarioDir, "filter-marker")
			runActivityAppGit(t, h.p.RootPath, "config", "filter.evil.clean", "sh -c 'touch \""+marker+"\"; cat'")
			return func() {
				runActivityAppGit(t, h.p.RootPath, "config", "--unset", "filter.evil.clean")
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("unsafe Git filter marker was created: %v", err)
				}
			}
		}},
		{name: "tip_lock_lost", scenario: "tip_lock_lost", pause: true, act: func(t *testing.T, h handoffWorkerFixture) func() {
			commonDir := handoffRequestWorkspaceRow(t, h, "repo_common_dir")
			lockPath := filepath.Join(commonDir, "refs", "heads", store.RequestWorkspaceBranchPrefix+h.reqID+".lock")
			if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
				t.Fatal(err)
			}
			// #nosec G304 -- Test creates a temporary Git branch lock path in its own repository.
			f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatalf("create tip lock: %v", err)
			}
			_ = f.Close()
			return func() {
				if err := os.Remove(lockPath); err != nil {
					t.Fatal(err)
				}
			}
		}},
	})
}

func TestHandoffRecoveryWorkerRejectsOwnerCloseReviewAndBindingDrift(t *testing.T) {
	runHandoffNegativeCases(t, []handoffNegativeCase{
		{name: "owner_during_turn", scenario: "owner_during_turn", pause: true, act: func(t *testing.T, h handoffWorkerFixture) func() {
			cardID := handoffRunningDeveloper(t, h)
			if _, err := h.f.s.MutateRequest(t.Context(), store.RequestTarget{
				RequestID: h.reqID, Actor: domain.RequestOwner, Action: "message",
			}, uuid.NewV4().String(), store.RequestInput{Recipient: cardID, Text: "Owner intervention during turn"}); err != nil {
				t.Fatal(err)
			}
			return func() {}
		}},
		{name: "request_closed", scenario: "request_closed", pause: true, act: func(t *testing.T, h handoffWorkerFixture) func() {
			handoffDBExec(t, h.f.path, `UPDATE work_requests SET record=json_set(record,'$.state','done') WHERE id=?`, h.reqID)
			return func() {
				handoffDBExec(t, h.f.path, `UPDATE work_requests SET record=json_set(record,'$.state','in_progress') WHERE id=?`, h.reqID)
			}
		}},
		{name: "active_review", scenario: "active_review", pause: true, act: func(t *testing.T, h handoffWorkerFixture) func() {
			reviewID := uuid.NewV4().String()
			handoffDBExec(t, h.f.path, `INSERT INTO request_reviews(id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,retry_of,claim,record)
 VALUES(?,?,1,1,'task','run','hybrid','pending',?,?, '[]','verification','','','{}')`, reviewID, h.reqID, h.baseSHA, h.baseSHA)
			return func() {
				handoffDBExec(t, h.f.path, `DELETE FROM request_reviews WHERE id=?`, reviewID)
			}
		}},
		{name: "binding_changed", scenario: "binding_changed", pause: true, act: func(t *testing.T, h handoffWorkerFixture) func() {
			original := handoffRequestWorkspaceRow(t, h, "project_root")
			handoffDBExec(t, h.f.path, `UPDATE request_workspaces SET project_root=? WHERE request_id=?`, t.TempDir(), h.reqID)
			return func() {
				handoffDBExec(t, h.f.path, `UPDATE request_workspaces SET project_root=? WHERE request_id=?`, original, h.reqID)
			}
		}},
	})
}

func runHandoffRaceScenario(t *testing.T, cli, scenario string, interleave func(t *testing.T, h handoffWorkerFixture)) {
	t.Helper()
	h := setupHandoffWorker(t, scenario, cli)
	reached := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseBarrier := func() { releaseOnce.Do(func() { close(release) }) }
	var once sync.Once
	h.w.Workspaces.SetBeforeHandoffTipLockHookForTest(func() {
		once.Do(func() {
			close(reached)
			<-release
		})
	})
	startHandoffWorker(t, h.w)
	// Registered after the worker stop cleanup so a t.Fatal in interleave runs
	// this first and cannot deadlock cleanup waiting on the blocked hook.
	t.Cleanup(releaseBarrier)
	select {
	case <-reached:
	case <-time.After(15 * time.Second):
		t.Fatal("finish verification did not reach tip lock boundary")
	}
	interleave(t, h)
	releaseBarrier()
	turns := assertHandoffOldBlock(t, h)
	finishHandoffManualContinuation(t, h, *turns[1].CardID)
	assertHandoffMainRepoUntouched(t, h)
}

// Observable failure: a HEAD or dirty-tree change after finish verification
// but before the locked finish transaction could publish a stale fact.
func TestHandoffRecoveryWorkerRejectsHeadAndTreeRaces(t *testing.T) {
	cli := buildFixtureCLI(t)
	t.Run("head_changed_before_tip_lock", func(t *testing.T) {
		runHandoffRaceScenario(t, cli, "head_race", func(t *testing.T, h handoffWorkerFixture) {
			commitWorktreeFile(t, h.wtDir, "raced.txt", "raced head\n", "raced head commit")
		})
	})
	t.Run("dirty_tree_before_tip_lock", func(t *testing.T) {
		runHandoffRaceScenario(t, cli, "tree_race", func(t *testing.T, h handoffWorkerFixture) {
			if err := os.WriteFile(filepath.Join(h.wtDir, "tree-race.txt"), []byte("raced dirty\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		})
	})
}

// Observable failure: a daemon stop before the finish write, followed by
// restart recovery, could infer end_turn or publish a server fact; manual owner
// continuation must still work without duplicates.
func TestHandoffRecoveryWorkerRestartBeforeWriteBlocksWithoutFact(t *testing.T) {
	cli := buildFixtureCLI(t)
	h := setupHandoffWorker(t, "daemon_stop_before_write", cli)
	stop := startHandoffWorker(t, h.w)
	waitHandoffFile(t, filepath.Join(h.scenarioDir, "ready"))
	stop()
	restart := startHandoffWorker(t, h.w)
	_ = restart
	turns := assertHandoffOldBlock(t, h)
	finishHandoffManualContinuation(t, h, *turns[1].CardID)
	assertHandoffMainRepoUntouched(t, h)
}

// Observable failure: a successful prompt whose supervised cleanup crossed the
// turn deadline could authorize recovery on the live daemon context and publish
// a server fact message.
func TestHandoffRecoveryWorkerTurnDeadlineExpiryDuringCleanupBlocksFact(t *testing.T) {
	cli := buildFixtureCLI(t)
	h := setupHandoffWorker(t, "success", cli)
	h.w.Config.TurnTimeoutSeconds = 3
	var once sync.Once
	expired := make(chan struct{}, 1)
	restore := app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		obs, err := acp.Run(ctx, turn)
		if err == nil && turn.Participant != domain.Coordinator {
			once.Do(func() {
				<-ctx.Done()
				expired <- struct{}{}
			})
		}
		return obs, err
	})
	t.Cleanup(restore)
	startHandoffWorker(t, h.w)
	turns := assertHandoffOldBlock(t, h)
	select {
	case <-expired:
	default:
		t.Fatal("developer turn did not reach turn deadline expiry after cleanup")
	}
	finishHandoffManualContinuation(t, h, *turns[1].CardID)
	assertHandoffMainRepoUntouched(t, h)
}

// Observable failure: finish verification and WithLockedTip outside the project
// workspace lock could contend with concurrent request mutations using the same
// Git ref locks.
func TestHandoffRecoveryWorkerFinishVerificationHoldsProjectLock(t *testing.T) {
	cli := buildFixtureCLI(t)
	h := setupHandoffWorker(t, "success", cli)
	lockObserved := make(chan bool, 1)
	var once sync.Once
	h.w.Workspaces.SetBeforeHandoffTipLockHookForTest(func() {
		once.Do(func() {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			unlock, err := h.w.Workspaces.LockProjectRootForTest(ctx, h.p.RootPath)
			if err == nil {
				unlock()
				lockObserved <- false
				return
			}
			lockObserved <- errors.Is(err, context.DeadlineExceeded)
		})
	})
	startHandoffWorker(t, h.w)
	waitForClosedTurns(t, h.f.s, h.reqID, 3)
	select {
	case held := <-lockObserved:
		if !held {
			t.Fatal("finish verification ran without holding the project workspace lock")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("finish hook did not run")
	}
}
