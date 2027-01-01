package app_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func writeTaskResultSlice3FullFakeACP(t *testing.T, stateFile string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-acp-slice3.py")
	src := `import json, os, subprocess, sys, uuid

STATE_FILE = ` + strconv.Quote(stateFile) + `

def load_state():
    if os.path.exists(STATE_FILE):
        with open(STATE_FILE) as f:
            return json.load(f)
    return {}

def save_state(st):
    tmp = STATE_FILE + ".tmp"
    with open(tmp, "w") as f:
        json.dump(st, f)
    os.replace(tmp, STATE_FILE)

def ctl(args, mutate=False):
    cmd = [
        os.environ["ARTEL_ACP_CLI"], "requests",
        *args,
        "--endpoint", os.environ["ARTEL_ACP_ENDPOINT"],
        "--agent-file", os.environ["ARTEL_REQUEST_CREDENTIAL_FILE"],
    ]
    if mutate:
        cmd.extend(["--request-id", str(uuid.uuid4())])
    out = subprocess.check_output(cmd, text=True)
    return json.loads(out) if out.strip() else {}

def git(cwd, *args):
    return subprocess.check_output(["git", "-C", cwd, *args], text=True).strip()

def handle_coordinator(req_id):
    req = ctl(["show", "--request", req_id])
    if req.get("state") == "todo":
        ctl(["start", "--request", req_id], mutate=True)
        cA = ctl(["add-card", "--request", req_id,
            "--title", "Task A: MR fix",
            "--subject", "Task A",
            "--deliverable-kind", "git", "--delivery-target", "mr",
            "--expected-result", "fix_a.txt committed for MR",
            "--acceptance-criteria", "fix_a.txt passes revmux",
            "--verification-method", "revmux"], mutate=True)
        cB = ctl(["add-card", "--request", req_id,
            "--title", "Task B: MR feature+tests",
            "--subject", "Task B",
            "--deliverable-kind", "git", "--delivery-target", "mr",
            "--expected-result", "feat_b.txt with tests committed for MR",
            "--acceptance-criteria", "feat_b.txt passes revmux",
            "--verification-method", "revmux"], mutate=True)
        ctl(["add-card", "--request", req_id,
            "--title", "Task C: ordered artifact report on B",
            "--depends-on", cB["id"],
            "--subject", "Task C report",
            "--deliverable-kind", "artifact", "--delivery-target", "local",
            "--expected-result", "Markdown audit report citing verified feat_b.txt",
            "--acceptance-criteria", "Report cites fixed_v3 from B",
            "--verification-method", "coordinator inspection of artifact"], mutate=True)
        ctl(["add-card", "--request", req_id,
            "--title", "Task D: independent local module",
            "--subject", "Task D",
            "--deliverable-kind", "git", "--delivery-target", "local",
            "--expected-result", "mod_d.txt committed locally",
            "--acceptance-criteria", "mod_d.txt passes revmux",
            "--verification-method", "revmux"], mutate=True)
        return

    cards = ctl(["cards", "--request", req_id]).get("items", [])
    acted = False
    for c in cards:
        if c["state"] != "review":
            continue
        if c.get("review_status") not in ("pending_review", "reverify_required"):
            continue
        cid = c["id"]
        spec = c.get("spec") or {}
        if spec.get("deliverable_kind") == "artifact":
            ctl(["move", "--request", req_id, "--card", cid,
                 "--state", "review", "--review-action", "accept",
                 "--expected-version", str(c["version"]),
                 "--reason", "verified ordered report artifact"], mutate=True)
            acted = True
            continue
        budget = ctl(["review-budget", "--request", req_id, "--card", cid])
        if budget.get("active_review_id"):
            continue
        if budget.get("latest_review_state") == "passed" and budget.get("latest_head_revision") == c.get("revision"):
            ctl(["move", "--request", req_id, "--card", cid,
                 "--state", "review", "--review-action", "accept",
                 "--expected-version", str(c["version"]),
                 "--reason", "revmux passed for " + c["title"]], mutate=True)
            acted = True
            continue
        if budget.get("exhausted"):
            pause = budget.get("pause")
            if pause and pause.get("mode") == "local_rework" and c.get("revision") == budget.get("latest_head_revision"):
                ctl(["move", "--request", req_id, "--card", cid,
                     "--state", "review", "--review-action", "rework",
                     "--expected-version", str(c["version"]),
                     "--reason", "apply local rework before owner +1"], mutate=True)
                acted = True
            continue
        if budget.get("latest_review_state") == "failed" and budget.get("latest_head_revision") == c.get("revision"):
            ctl(["move", "--request", req_id, "--card", cid,
                 "--state", "review", "--review-action", "rework",
                 "--expected-version", str(c["version"]),
                 "--reason", "fix revmux findings"], mutate=True)
            acted = True
            continue
        if "request_review" in (budget.get("available_actions") or []):
            ctl(["request-review", "--request", req_id, "--card", cid,
                 "--revision", c["revision"],
                 "--verification", "card tests passed"], mutate=True)
            acted = True
            continue

    cards = ctl(["cards", "--request", req_id]).get("items", [])
    if cards and all(c["state"] == "done" for c in cards):
        close_args = [
            "close", "--request", req_id,
            "--verification", "A/B MRs published, C artifact verified against B@v3, D local module verified",
            "--summary", "Completed A, B, C(artifact), D",
        ]
        for c in cards:
            close_args.extend(["--card-version", f"{c['id']}@{c['version']}"])
        ctl(close_args, mutate=True)
        return
    if not acted:
        ctl(["message", "--request", req_id, "--recipient", "owner", "--text", "coordinator waiting"], mutate=True)

def handle_developer(req_id, card_id, cwd):
    card = ctl(["card", "--request", req_id, "--card", card_id])
    title = card["title"]
    spec = card.get("spec") or {}
    st = load_state()
    attempt = st.get(card_id, 0) + 1
    st[card_id] = attempt
    save_state(st)

    if card["state"] == "planned":
        card = ctl(["move", "--request", req_id, "--card", card_id,
                    "--state", "development",
                    "--expected-version", str(card["version"])], mutate=True)

    if spec.get("deliverable_kind") == "artifact":
        if os.path.exists(os.path.join(cwd, ".git")):
            raise RuntimeError("artifact turn must run in isolated .git-free snapshot, not a live git worktree")
        feat_path = os.path.join(cwd, "feat_b.txt")
        if os.access(feat_path, os.W_OK):
            raise RuntimeError("artifact turn input snapshot file must be read-only")
        feat_b = open(feat_path).read().strip()
        report = f"# Report on Task B\n\nObserved verified B content: {feat_b}\n"
        ctl(["move", "--request", req_id, "--card", card_id,
             "--state", "review", "--expected-version", str(card["version"]),
             "--artifact-content", report,
             "--artifact-media-type", "text/markdown",
             "--reason", "submit ordered report artifact",
             "--evidence", "inspected feat_b.txt=" + feat_b], mutate=True)
        return

    if title.startswith("Task A"):
        fname, body = "fix_a.txt", "fix A v1\n"
    elif title.startswith("Task B"):
        fname = "feat_b.txt"
        body = "fixed_v3\n" if attempt >= 3 else f"draft_v{attempt}\n"
    else:
        fname, body = "mod_d.txt", "module D v1\n"

    with open(os.path.join(cwd, fname), "w") as f:
        f.write(body)
    git(cwd, "add", fname)
    git(cwd, "-c", "user.name=Dev", "-c", "user.email=dev@example.invalid", "commit", "-qm", f"{title} attempt {attempt}")
    sha = git(cwd, "rev-parse", "HEAD")

    if card["state"] == "review" and card.get("review_status") == "rework_requested":
        ctl(["move", "--request", req_id, "--card", card_id,
             "--state", "review", "--review-action", "resubmit",
             "--expected-version", str(card["version"]),
             "--revision", sha, "--reason", f"resubmit {attempt}",
             "--evidence", f"verified {fname} attempt {attempt}"], mutate=True)
    else:
        ctl(["move", "--request", req_id, "--card", card_id,
             "--state", "review", "--expected-version", str(card["version"]),
             "--revision", sha, "--reason", f"submit {attempt}",
             "--evidence", f"verified {fname} attempt {attempt}"], mutate=True)

cwd = os.getcwd()
cred = json.load(open(os.environ["ARTEL_REQUEST_CREDENTIAL_FILE"]))
req_id = cred["request_id"]
participant = cred["participant"]

for line in sys.stdin:
    req = json.loads(line)
    mid = req.get("id")
    m = req.get("method")
    if m == "initialize":
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {
            "protocolVersion": 1,
            "agentCapabilities": {"loadSession": False},
            "agentInfo": {"name": "fake-acp-slice3", "version": "1"},
        }}), flush=True)
    elif m == "session/new":
        cwd = req.get("params", {}).get("cwd") or cwd
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {
            "sessionId": "s-" + participant,
            "configOptions": [{"id": "model", "type": "select", "currentValue": "m", "options": [{"value": "m"}]}],
        }}), flush=True)
    elif m == "session/set_config_option":
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {
            "sessionId": "s-" + participant,
            "configOptions": [{"id": "model", "type": "select", "currentValue": req["params"]["value"], "options": [{"value": "m"}]}],
        }}), flush=True)
    elif m == "session/prompt":
        if participant == "coordinator":
            handle_coordinator(req_id)
        else:
            handle_developer(req_id, participant, cwd)
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {"stopReason": "end_turn"}}), flush=True)
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeNonGitArtifactFakeACP(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-acp-nongit.py")
	src := `import json, os, subprocess, sys, uuid

def ctl(args, mutate=False):
    cmd = [
        os.environ["ARTEL_ACP_CLI"], "requests",
        *args,
        "--endpoint", os.environ["ARTEL_ACP_ENDPOINT"],
        "--agent-file", os.environ["ARTEL_REQUEST_CREDENTIAL_FILE"],
    ]
    if mutate:
        cmd.extend(["--request-id", str(uuid.uuid4())])
    out = subprocess.check_output(cmd, text=True)
    return json.loads(out) if out.strip() else {}

def handle_coordinator(req_id):
    req = ctl(["show", "--request", req_id])
    if req.get("state") == "todo":
        ctl(["start", "--request", req_id], mutate=True)
        ctl(["add-card", "--request", req_id,
            "--title", "Risk Analysis Report",
            "--subject", "Risk report",
            "--deliverable-kind", "artifact", "--delivery-target", "local",
            "--expected-result", "Verified risk analysis Markdown report",
            "--acceptance-criteria", "Covers all brief items with concrete mitigations",
            "--verification-method", "coordinator review of report artifact"], mutate=True)
        return
    cards = ctl(["cards", "--request", req_id]).get("items", [])
    for c in cards:
        if c["state"] == "review" and c.get("review_status") == "pending_review":
            ctl(["move", "--request", req_id, "--card", c["id"],
                 "--state", "review", "--review-action", "accept",
                 "--expected-version", str(c["version"]),
                 "--reason", "report satisfies criteria"], mutate=True)
    cards = ctl(["cards", "--request", req_id]).get("items", [])
    if cards and all(c["state"] == "done" for c in cards):
        ctl(["close", "--request", req_id,
             "--verification", "standalone report artifact verified without Git",
             "--summary", "Delivered verified standalone Markdown risk report"], mutate=True)

def handle_developer(req_id, card_id, cwd):
    card = ctl(["card", "--request", req_id, "--card", card_id])
    if card["state"] == "planned":
        card = ctl(["move", "--request", req_id, "--card", card_id,
                    "--state", "development",
                    "--expected-version", str(card["version"])], mutate=True)
    brief = open(os.path.join(cwd, "brief.txt")).read().strip()
    report = f"# Risk Analysis Report\n\nSource brief: {brief}\n- Mitigation 1: verified.\n"
    ctl(["move", "--request", req_id, "--card", card_id,
         "--state", "review", "--expected-version", str(card["version"]),
         "--artifact-content", report,
         "--artifact-media-type", "text/markdown",
         "--reason", "submit standalone report",
         "--evidence", "checked against brief.txt"], mutate=True)

cwd = os.getcwd()
cred = json.load(open(os.environ["ARTEL_REQUEST_CREDENTIAL_FILE"]))
req_id = cred["request_id"]
participant = cred["participant"]

for line in sys.stdin:
    req = json.loads(line)
    mid = req.get("id")
    m = req.get("method")
    if m == "initialize":
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {
            "protocolVersion": 1,
            "agentCapabilities": {"loadSession": False},
            "agentInfo": {"name": "fake-acp-nongit", "version": "1"},
        }}), flush=True)
    elif m == "session/new":
        cwd = req.get("params", {}).get("cwd") or cwd
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {
            "sessionId": "s-" + participant,
            "configOptions": [{"id": "model", "type": "select", "currentValue": "m", "options": [{"value": "m"}]}],
        }}), flush=True)
    elif m == "session/set_config_option":
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {
            "sessionId": "s-" + participant,
            "configOptions": [{"id": "model", "type": "select", "currentValue": req["params"]["value"], "options": [{"value": "m"}]}],
        }}), flush=True)
    elif m == "session/prompt":
        if participant == "coordinator":
            handle_coordinator(req_id)
        else:
            handle_developer(req_id, participant, cwd)
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {"stopReason": "end_turn"}}), flush=True)
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func startSlice3DaemonInstance(
	t *testing.T,
	dbPath, dataDir, tokenFile, ownerToken, cli string,
	acpCfg acp.Config,
	recipient app.DeliveryTarget,
	extraPaths ...string,
) (*store.Store, *app.RequestWorkspaces, *app.RevisionDeliveryService, *local.DaemonRecord, func()) {
	t.Helper()
	ctx := t.Context()
	s, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecoverRevisionDeliveries(ctx); err != nil {
		_ = s.Close()
		t.Fatalf("RecoverRevisionDeliveries on startup: %v", err)
	}
	inst, err := s.RequestInstance(ctx)
	if err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	restricted := append([]string{app.GrantDirectory(dataDir, inst), tokenFile, cli}, extraPaths...)
	workspaces := app.NewRequestWorkspaces(s, dataDir, restricted...)
	workspaces.SetReviewPolicies(app.ReviewPoliciesFromACP(acpCfg))
	delSvc := app.NewRevisionDeliveryService(s, workspaces, recipient)
	record := serveACPFixture(t, cli, s, ownerToken, api.New(ctx, s,
		api.WithRequestWorkspaces(workspaces),
		api.WithRevisionDelivery(delSvc),
	))
	workers := app.ACPWorkers{
		Config: acpCfg, Database: s,
		Paths:      local.Paths{DataDir: dataDir, TokenFile: tokenFile},
		OwnerToken: ownerToken, Endpoint: record.Endpoint, Daemon: record, Workspaces: workspaces,
	}
	wCtx, cancel := context.WithCancel(ctx)
	wDone := make(chan error, 1)
	go func() { wDone <- workers.Run(wCtx) }()
	stop := func() {
		cancel()
		if wErr := <-wDone; wErr != nil {
			t.Logf("workers exited: %v", wErr)
		}
		_ = s.Close()
	}
	return s, workspaces, delSvc, record, stop
}

func waitForSlice3Cards(t *testing.T, cli, endpoint, tokenFile, reqID string, timeout time.Duration, pred func(map[string]domain.RequestCard) bool) map[string]domain.RequestCard {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last map[string]domain.RequestCard
	for time.Now().Before(deadline) {
		raw := runOwnerArtelctlJSON(t, cli, endpoint, tokenFile, "cards", "--request", reqID)
		var page struct {
			Items []domain.RequestCard `json:"items"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatal(err)
		}
		byKey := map[string]domain.RequestCard{}
		for _, c := range page.Items {
			switch {
			case strings.HasPrefix(c.Title, "Task A"):
				byKey["A"] = c
			case strings.HasPrefix(c.Title, "Task B"):
				byKey["B"] = c
			case strings.HasPrefix(c.Title, "Task C"):
				byKey["C"] = c
			case strings.HasPrefix(c.Title, "Task D"):
				byKey["D"] = c
			}
		}
		last = byKey
		if pred(byKey) {
			return byKey
		}
		time.Sleep(100 * time.Millisecond)
	}
	evRaw := runOwnerArtelctlJSON(t, cli, endpoint, tokenFile, "events", "--request", reqID)
	var bBud []byte
	if bCard, ok := last["B"]; ok {
		bBud = runOwnerArtelctlJSON(t, cli, endpoint, tokenFile, "review-budget", "--request", reqID, "--card", bCard.ID)
	}
	t.Fatalf("timed out waiting for slice3 card condition; last=%+v\nbBudget=%s\nevents=%s", last, bBud, evRaw)
	return nil
}

type slice3SyntheticFixture struct {
	t          *testing.T
	cli        string
	dbPath     string
	dataDir    string
	repoDir    string
	cfgDir     string
	revHome    string
	coordHome  string
	devHome    string
	tokenFile  string
	ownerToken string
	projID     string
	acpCfg     acp.Config
	recipient  *recordingTestRecipient
}

func newSlice3SyntheticFixture(t *testing.T) *slice3SyntheticFixture {
	t.Helper()
	ctx := t.Context()
	cli := buildFixtureCLI(t)
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	repoDir := filepath.Join(base, "repo")
	cfgDir := filepath.Join(base, "rev-cfg")
	revHome := filepath.Join(base, "rev-home")
	coordHome := filepath.Join(base, "coord-home")
	devHome := filepath.Join(base, "dev-home")
	ownerDir := filepath.Join(base, "owner")
	for _, d := range []string{dataDir, repoDir, cfgDir, revHome, coordHome, devHome, ownerDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	initFixtureGitRepo(t, repoDir)
	dbPath := filepath.Join(dataDir, "artel.sqlite")
	sInit, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	mode := domain.ReviewModeRevmux
	f := &fixture{t: t, s: sInit, a: app.New(sInit), path: dbPath}
	proj := decode[domain.Project](t, f.run(app.Command{
		Action: app.CreateProject, Name: ptr("FullSyntheticABCD"), RootPath: ptr(repoDir), ReviewMode: &mode,
	}))
	_ = sInit.Close()

	fakeRevmux := writeTaskResultSlice2RevmuxStub(t, filepath.Join(base, "revmux-calls.jsonl"))
	fakeACP := writeTaskResultSlice3FullFakeACP(t, filepath.Join(base, "acp-dev-state.json"))
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(ownerDir, "owner.token")
	ownerToken, err := local.InitToken(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	acpCfg := acp.Config{
		Artelctl:           cli,
		TurnTimeoutSeconds: 30,
		Projects: map[string]acp.Project{
			proj.ID: {
				MaxConcurrentRequests: 1,
				Coordinator:           acp.Profile{Command: []string{python, fakeACP}, Home: coordHome, Model: "m"},
				Developer:             acp.Profile{Command: []string{python, fakeACP}, Home: devHome, Model: "m"},
				Review: &acp.ReviewConfig{
					Binary: fakeRevmux, ConfigDir: cfgDir, Home: revHome,
					TimeoutSeconds: 10, InitialProfile: acp.DefaultReviewInitialProfile,
					ConfirmProfile: acp.DefaultReviewConfirmProfile, MaxRounds: 2,
					CodexSandbox: acp.DefaultReviewCodexSandbox,
				},
			},
		},
	}
	return &slice3SyntheticFixture{
		t: t, cli: cli, dbPath: dbPath, dataDir: dataDir, repoDir: repoDir,
		cfgDir: cfgDir, revHome: revHome, coordHome: coordHome, devHome: devHome,
		tokenFile: tokenFile, ownerToken: ownerToken, projID: proj.ID,
		acpCfg: acpCfg, recipient: &recordingTestRecipient{},
	}
}

func runSlice3Phase1AndPublishA(
	fx *slice3SyntheticFixture, s *store.Store, workspaces *app.RequestWorkspaces,
	delSvc *app.RevisionDeliveryService, endpoint, reqID string,
) (map[string]domain.RequestCard, domain.CardDelivery) {
	t := fx.t
	ctx := t.Context()
	cards := waitForSlice3Cards(t, fx.cli, endpoint, fx.tokenFile, reqID, 30*time.Second, func(m map[string]domain.RequestCard) bool {
		if len(m) < 4 || m["A"].State != "pull_request" || m["D"].State != "done" || m["C"].State != "planned" {
			return false
		}
		bRaw := runOwnerArtelctlJSON(t, fx.cli, endpoint, fx.tokenFile, "review-budget", "--request", reqID, "--card", m["B"].ID)
		var b domain.CardReviewBudget
		return json.Unmarshal(bRaw, &b) == nil && b.Exhausted && b.ActiveReviewID == ""
	})
	if cards["A"].ResultState == nil || cards["A"].ResultState.PublicationState != domain.CardPublicationStateAwaitingPublishApproval {
		t.Fatalf("expected A awaiting_publish_approval, got %+v", cards["A"].ResultState)
	}
	if cards["C"].DependenciesReady == nil || *cards["C"].DependenciesReady || len(cards["C"].UnsatisfiedDependencies) != 1 || cards["C"].UnsatisfiedDependencies[0] != cards["B"].ID {
		t.Fatalf("expected C waiting strictly on B, got %+v", cards["C"])
	}
	diffA, err := workspaces.InspectCardDiffPatch(ctx, reqID, cards["A"].ID, "task")
	if err != nil || !strings.Contains(diffA.Patch, "fix_a.txt") || strings.Contains(diffA.Patch, "mod_d.txt") {
		t.Fatalf("expected isolated A diff, got err=%v patch=%q", err, diffA.Patch)
	}
	allow := true
	if _, err := s.SetProjectDeliveryPolicy(ctx, fx.projID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: &allow, CreatePullRequest: &allow,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetRequestDeliveryPolicy(ctx, reqID, uuid.NewV4().String(), store.SetRequestDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: &allow, CreatePullRequest: &allow,
	}); err != nil {
		t.Fatal(err)
	}
	delA, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: reqID, CardID: cards["A"].ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest, Revision: cards["A"].Revision,
	})
	if err != nil || delA.State != domain.RevisionDeliveryStateSucceeded {
		t.Fatalf("publish A MR failed: %+v err=%v", delA, err)
	}
	return cards, delA
}

func runSlice3Phase2LocalReworkB(
	fx *slice3SyntheticFixture, endpoint, reqID, cardBID string,
) (bBudget domain.CardReviewBudget, pausedB domain.CardReviewPauseResult, revBv3 string) {
	t := fx.t
	waitBudgetDeadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(waitBudgetDeadline) {
		if err := json.Unmarshal(runOwnerArtelctlJSON(t, fx.cli, endpoint, fx.tokenFile,
			"review-budget", "--request", reqID, "--card", cardBID), &bBudget); err != nil {
			t.Fatal(err)
		}
		if bBudget.Exhausted && !bBudget.ActiveTurn && bBudget.CurrentReviewBlockEventID != "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if bBudget.ActiveTurn || bBudget.CurrentReviewBlockEventID == "" {
		t.Fatalf("expected settled exhausted budget for B, got %+v", bBudget)
	}
	rawPause := runOwnerArtelctlJSON(t, fx.cli, endpoint, fx.tokenFile,
		"review-pause", "--request", reqID, "--card", cardBID,
		"--mode", domain.ReviewPauseModeLocalRework,
		"--expected-review-id", bBudget.LatestReviewID,
		"--expected-block-event-id", bBudget.CurrentReviewBlockEventID,
		"--reason", "fix B locally before +1",
		"--request-id", uuid.NewV4().String(),
	)
	if err := json.Unmarshal(rawPause, &pausedB); err != nil {
		t.Fatal(err)
	}
	runOwnerArtelctlJSON(t, fx.cli, endpoint, fx.tokenFile,
		"message", "--request", reqID, "--recipient", domain.Coordinator,
		"--text", "Please rework card B to produce fixed_v3", "--request-id", uuid.NewV4().String(),
	)
	waitV3Deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(waitV3Deadline) {
		var curB domain.CardReviewBudget
		if err := json.Unmarshal(runOwnerArtelctlJSON(t, fx.cli, endpoint, fx.tokenFile,
			"review-budget", "--request", reqID, "--card", cardBID), &curB); err != nil {
			t.Fatal(err)
		}
		if curB.CandidateResultVersion == 3 && curB.CandidateRevision != "" && !curB.ActiveTurn {
			return bBudget, pausedB, curB.CandidateRevision
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("developer B did not submit v3 under local_rework")
	return bBudget, pausedB, ""
}

func waitForSlice3RequestDone(t *testing.T, cli, endpoint, tokenFile, reqID string, timeout time.Duration) domain.Request {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var finalReq domain.Request
	for time.Now().Before(deadline) {
		if err := json.Unmarshal(runOwnerArtelctlJSON(t, cli, endpoint, tokenFile, "show", "--request", reqID), &finalReq); err != nil {
			t.Fatal(err)
		}
		if finalReq.State == "done" {
			return finalReq
		}
		time.Sleep(100 * time.Millisecond)
	}
	return finalReq
}

func assertSlice3FinalArtifactAndBudgets(
	fx *slice3SyntheticFixture, endpoint, reqID, revBv3 string, cards map[string]domain.RequestCard,
) {
	t := fx.t
	finalReq := waitForSlice3RequestDone(t, fx.cli, endpoint, fx.tokenFile, reqID, 30*time.Second)
	if finalReq.State != "done" || finalReq.TaskProgress == nil || finalReq.TaskProgress.Completed != 4 {
		t.Fatalf("expected Request done with 4/4 completed tasks, got %+v", finalReq)
	}
	assertSlice3ArtifactCardC(fx, endpoint, reqID, revBv3, cards)
	assertSlice3SiblingBudgetsUntouched(fx, endpoint, reqID, cards)
}

func assertSlice3ArtifactCardC(fx *slice3SyntheticFixture, endpoint, reqID, revBv3 string, cards map[string]domain.RequestCard) {
	t := fx.t
	resCRaw := runOwnerArtelctlJSON(t, fx.cli, endpoint, fx.tokenFile, "card-results", "--request", reqID, "--card", cards["C"].ID)
	var resCList struct {
		Items []domain.CardResult `json:"items"`
	}
	if err := json.Unmarshal(resCRaw, &resCList); err != nil || len(resCList.Items) != 1 {
		t.Fatalf("expected 1 artifact CardResult for C, got %s err=%v", resCRaw, err)
	}
	cRes := resCList.Items[0]
	wantSum := sha256.Sum256([]byte(cRes.ArtifactContent))
	if cRes.DeliverableKind != domain.DeliverableKindArtifact || cRes.HeadRevision != "" || cRes.Branch != "" ||
		cRes.ArtifactMediaType != "text/markdown" || cRes.ArtifactDigest != hex.EncodeToString(wantSum[:]) ||
		!strings.Contains(cRes.ArtifactContent, "fixed_v3") {
		t.Fatalf("unexpected artifact result for C: %+v", cRes)
	}
	if len(cRes.Dependencies) != 1 || cRes.Dependencies[0].CardID != cards["B"].ID ||
		cRes.Dependencies[0].ResultVersion != 3 || cRes.Dependencies[0].Revision != revBv3 {
		t.Fatalf("expected C artifact pinned to B@v3 (%s), got %+v", revBv3, cRes.Dependencies)
	}
	if branches := runDeliveryGit(t, fx.repoDir, "branch", "--list", "artel/task/"+cards["C"].ID); branches != "" {
		t.Fatalf("expected ZERO Git branch for artifact task C, found %q", branches)
	}
}

func assertSlice3SiblingBudgetsUntouched(fx *slice3SyntheticFixture, endpoint, reqID string, cards map[string]domain.RequestCard) {
	t := fx.t
	for _, key := range []string{"A", "D"} {
		var bud domain.CardReviewBudget
		if err := json.Unmarshal(runOwnerArtelctlJSON(t, fx.cli, endpoint, fx.tokenFile,
			"review-budget", "--request", reqID, "--card", cards[key].ID), &bud); err != nil {
			t.Fatal(err)
		}
		if bud.ConsumedRounds != 1 || bud.EffectiveMaxRounds != 2 || bud.OwnerGrantedRounds != 0 {
			t.Fatalf("expected card %s budget 1/2 (0 grants), got %+v", key, bud)
		}
	}
}

func TestTaskResultV1FullSyntheticControlABCDWithArtifactMRRestartAndReplay(t *testing.T) {
	ctx := t.Context()
	fx := newSlice3SyntheticFixture(t)
	s, workspaces, delSvc, rec, stop := startSlice3DaemonInstance(
		t, fx.dbPath, fx.dataDir, fx.tokenFile, fx.ownerToken, fx.cli, fx.acpCfg, fx.recipient,
		fx.cfgDir, fx.revHome, fx.coordHome, fx.devHome,
	)

	var created domain.Request
	rawCreate := runOwnerArtelctlJSON(t, fx.cli, rec.Endpoint, fx.tokenFile,
		"create", "--project", fx.projID,
		"--goal", "Stabilize the checkout service, cover edge cases with tests, prepare an operational release note after the fix, and refresh local diagnostics",
		"--request-id", uuid.NewV4().String(),
	)
	if err := json.Unmarshal(rawCreate, &created); err != nil {
		t.Fatal(err)
	}
	if created.ProtocolVersion != domain.RequestProtocolTaskResult {
		t.Fatalf("expected default coordinator request protocol=task_result_v1, got %q", created.ProtocolVersion)
	}

	cards, delA := runSlice3Phase1AndPublishA(fx, s, workspaces, delSvc, rec.Endpoint, created.ID)
	bBudget, pausedB, revBv3 := runSlice3Phase2LocalReworkB(fx, rec.Endpoint, created.ID, cards["B"].ID)

	// Phase 3: Full daemon restart (close workers + store, reopen + recover, restart workers)!
	stop()
	_, workspaces, delSvc, rec, stop = startSlice3DaemonInstance(
		t, fx.dbPath, fx.dataDir, fx.tokenFile, fx.ownerToken, fx.cli, fx.acpCfg, fx.recipient,
		fx.cfgDir, fx.revHome, fx.coordHome, fx.devHome,
	)
	defer stop()

	continueKey := uuid.NewV4().String()
	contArgs := []string{
		"review-continue", "--request", created.ID, "--card", cards["B"].ID,
		"--revision", revBv3, "--verification", "owner verified B@v3 after restart",
		"--reason", "grant +1 for B@v3", "--expected-review-id", bBudget.LatestReviewID,
		"--expected-pause-id", pausedB.Pause.PauseID, "--expected-result-version", "3",
		"--request-id", continueKey,
	}
	runOwnerArtelctlJSON(t, fx.cli, rec.Endpoint, fx.tokenFile, contArgs...)
	runOwnerArtelctlJSON(t, fx.cli, rec.Endpoint, fx.tokenFile, contArgs...) // idempotent replay

	cards = waitForSlice3Cards(t, fx.cli, rec.Endpoint, fx.tokenFile, created.ID, 25*time.Second, func(m map[string]domain.RequestCard) bool {
		return m["B"].State == "pull_request" && m["B"].Revision == revBv3
	})
	delB, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: created.ID, CardID: cards["B"].ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest, Revision: revBv3,
	})
	if err != nil || delB.State != domain.RevisionDeliveryStateSucceeded || delB.ExternalRef == delA.ExternalRef || delB.Branch == delA.Branch {
		t.Fatalf("publish B MR failed or collided with A: A=%+v B=%+v err=%v", delA, delB, err)
	}
	diffB, err := workspaces.InspectCardDiffPatch(ctx, created.ID, cards["B"].ID, "task")
	if err != nil || !strings.Contains(diffB.Patch, "feat_b.txt") || strings.Contains(diffB.Patch, "fix_a.txt") {
		t.Fatalf("expected isolated diff for B without A, got err=%v patch=%q", err, diffB.Patch)
	}
	assertSlice3FinalArtifactAndBudgets(fx, rec.Endpoint, created.ID, revBv3, cards)
}

func setupAndValidateNonGitAndBrokenGitProjects(t *testing.T, dbPath, dataDir, nonGitDir, brokenGitDir string) domain.Project {
	t.Helper()
	ctx := t.Context()
	sInit, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sInit.Close() }()
	svc := app.New(sInit)
	noneMode := domain.ProjectWorkspaceModeNone
	revmuxMode := domain.ReviewModeRevmux
	if _, err := svc.Execute(ctx, uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: ptr("BadNonGitRevmux"), RootPath: ptr(nonGitDir),
		WorkspaceMode: &noneMode, ReviewMode: &revmuxMode,
	}); err == nil {
		t.Fatal("expected workspace_mode=none + review_mode=revmux to be rejected")
	}
	projRes, err := svc.Execute(ctx, uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: ptr("AuditReports"), RootPath: ptr(nonGitDir), WorkspaceMode: &noneMode,
	})
	if err != nil {
		t.Fatalf("create non-git project: %v", err)
	}
	var nonGitProj domain.Project
	if err := json.Unmarshal(projRes.Body, &nonGitProj); err != nil || nonGitProj.WorkspaceMode != domain.ProjectWorkspaceModeNone {
		t.Fatalf("unexpected non-git project: %+v err=%v", nonGitProj, err)
	}
	gitMode := domain.ProjectWorkspaceModeGit
	if _, err := svc.Execute(ctx, uuid.NewV4().String(), "PATCH", "/v1/projects/"+nonGitProj.ID, app.Command{
		Action: app.EditProject, ProjectID: nonGitProj.ID, ExpectedVersion: nonGitProj.Version, WorkspaceMode: &gitMode,
	}); err == nil {
		t.Fatal("expected mutating project workspace_mode on edit to be rejected")
	}
	brokenRes, err := svc.Execute(ctx, uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: ptr("BrokenGitProj"), RootPath: ptr(brokenGitDir),
	})
	if err != nil {
		t.Fatalf("create broken-git project: %v", err)
	}
	var brokenProj domain.Project
	if err := json.Unmarshal(brokenRes.Body, &brokenProj); err != nil || brokenProj.EffectiveWorkspaceMode() != domain.ProjectWorkspaceModeGit {
		t.Fatalf("unexpected default git project: %+v err=%v", brokenProj, err)
	}
	wsTmp := app.NewRequestWorkspaces(sInit, dataDir)
	brokenReqRes, err := wsTmp.MutateRequest(ctx, store.RequestTarget{
		Action: "create", Actor: domain.RequestOwner,
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: brokenProj.ID, Goal: "Must fail closed without Git repo",
	})
	if err == nil {
		var brokenReq domain.Request
		_ = json.Unmarshal(brokenReqRes.Body, &brokenReq)
		if _, startErr := wsTmp.MutateRequest(ctx, store.RequestTarget{
			Action: "start", Actor: domain.Coordinator, RequestID: brokenReq.ID,
		}, uuid.NewV4().String(), store.RequestInput{}); startErr == nil {
			t.Fatal("expected workspace_mode=git project on non-Git directory to fail closed on start (must never fall back to none)")
		}
	}
	return nonGitProj
}

func TestTaskResultV1StandaloneNonGitArtifactProjectAndBrokenGitFailClosed(t *testing.T) {
	cli := buildFixtureCLI(t)
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	nonGitDir := filepath.Join(base, "report-workspace")
	brokenGitDir := filepath.Join(base, "broken-git-dir")
	coordHome := filepath.Join(base, "coord-home")
	devHome := filepath.Join(base, "dev-home")
	ownerDir := filepath.Join(base, "owner")
	for _, d := range []string{dataDir, nonGitDir, brokenGitDir, coordHome, devHome, ownerDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(nonGitDir, "brief.txt"), []byte("Q4 audit scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, "artel.sqlite")
	nonGitProj := setupAndValidateNonGitAndBrokenGitProjects(t, dbPath, dataDir, nonGitDir, brokenGitDir)

	fakeACP := writeNonGitArtifactFakeACP(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(ownerDir, "owner.token")
	ownerToken, err := local.InitToken(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	acpCfg := acp.Config{
		Artelctl:           cli,
		TurnTimeoutSeconds: 30,
		Projects: map[string]acp.Project{
			nonGitProj.ID: {
				MaxConcurrentRequests: 1,
				Coordinator:           acp.Profile{Command: []string{python, fakeACP}, Home: coordHome, Model: "m"},
				Developer:             acp.Profile{Command: []string{python, fakeACP}, Home: devHome, Model: "m"},
			},
		},
	}
	_, _, _, rec, stop := startSlice3DaemonInstance(
		t, dbPath, dataDir, tokenFile, ownerToken, cli, acpCfg, nil, coordHome, devHome,
	)
	defer stop()

	var created domain.Request
	rawCreate := runOwnerArtelctlJSON(t, cli, rec.Endpoint, tokenFile,
		"create", "--project", nonGitProj.ID, "--goal", "Prepare standalone Q4 risk report",
		"--request-id", uuid.NewV4().String(),
	)
	if err := json.Unmarshal(rawCreate, &created); err != nil || created.ProtocolVersion != domain.RequestProtocolTaskResult {
		t.Fatalf("expected non-git request default task_result_v1, got %+v err=%v", created, err)
	}
	finalReq := waitForSlice3RequestDone(t, cli, rec.Endpoint, tokenFile, created.ID, 25*time.Second)
	assertStandaloneNonGitReportCompleted(t, cli, rec.Endpoint, tokenFile, nonGitDir, created.ID, finalReq)
}

func assertStandaloneNonGitReportCompleted(t *testing.T, cli, endpoint, tokenFile, nonGitDir, reqID string, finalReq domain.Request) {
	t.Helper()
	if finalReq.State != "done" || finalReq.Result == nil || finalReq.Result.Revision != "" {
		t.Fatalf("expected standalone non-Git request done with empty Git revision, got %+v", finalReq)
	}
	var cardsPage struct {
		Items []domain.RequestCard `json:"items"`
	}
	if err := json.Unmarshal(runOwnerArtelctlJSON(t, cli, endpoint, tokenFile, "cards", "--request", reqID), &cardsPage); err != nil || len(cardsPage.Items) != 1 {
		t.Fatalf("expected 1 standalone artifact card, got %+v err=%v", cardsPage, err)
	}
	var resList struct {
		Items []domain.CardResult `json:"items"`
	}
	if err := json.Unmarshal(runOwnerArtelctlJSON(t, cli, endpoint, tokenFile, "card-results", "--request", reqID, "--card", cardsPage.Items[0].ID), &resList); err != nil || len(resList.Items) != 1 {
		t.Fatalf("expected 1 artifact CardResult, got %+v err=%v", resList, err)
	}
	art := resList.Items[0]
	wantSum := sha256.Sum256([]byte(art.ArtifactContent))
	if art.DeliverableKind != domain.DeliverableKindArtifact || art.ArtifactDigest != hex.EncodeToString(wantSum[:]) ||
		art.HeadRevision != "" || art.Branch != "" || !strings.Contains(art.ArtifactContent, "Q4 audit scope") {
		t.Fatalf("unexpected standalone non-git artifact result: %+v", art)
	}
	if _, err := os.Stat(filepath.Join(nonGitDir, ".git")); !os.IsNotExist(err) {
		t.Fatalf("expected zero .git directory in non-git project workspace, stat err=%v", err)
	}
}

type artifactVerifierFixture struct {
	s          *store.Store
	ws         *app.RequestWorkspaces
	proj       domain.Project
	req        domain.Request
	card       domain.RequestCard
	workers    *app.ACPWorkers
	snap       *app.ACPRuntimeSnapshot
	rawChecks  *acp.DeliveryChecksConfig
	checkGuard *store.RequestCommitGuard
}

func setupStandaloneArtifactVerifierFixture(t *testing.T) *artifactVerifierFixture {
	t.Helper()
	ctx := t.Context()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	nonGitDir := filepath.Join(base, "art-proj")
	verifierDir := filepath.Join(base, "verifiers")
	coordHome := filepath.Join(base, "coord-home")
	devHome := filepath.Join(base, "dev-home")
	ownerDir := filepath.Join(base, "owner")
	for _, d := range []string{dataDir, nonGitDir, verifierDir, coordHome, devHome, ownerDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	verifierScript := filepath.Join(verifierDir, "check-artifact.sh")
	scriptBody := "#!/bin/sh\nset -eu\ntest -n \"${ARTEL_CHECK_ARTIFACT_FILE:-}\"\ntest -n \"${ARTEL_CHECK_ARTIFACT_DIGEST:-}\"\ngrep -q 'VERIFIED_TOKEN' \"$ARTEL_CHECK_ARTIFACT_FILE\"\n"
	if err := os.WriteFile(verifierScript, []byte(scriptBody), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- ephemeral test verifier script must be owner-executable
	if err := os.Chmod(verifierScript, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	modeNone := domain.ProjectWorkspaceModeNone
	checks := []domain.AcceptanceCheckSpec{{
		ID: "art_schema", Kind: domain.AcceptanceCheckKindArtifact,
		Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "art_verify",
	}}
	projRes, err := app.New(s).Execute(ctx, uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: ptr("VerifiedArtifactProj"),
		RootPath: ptr(nonGitDir), WorkspaceMode: &modeNone, AcceptanceChecks: &checks,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	var proj domain.Project
	_ = json.Unmarshal(projRes.Body, &proj)

	ws := app.NewRequestWorkspaces(s, dataDir)
	reqRes, err := ws.MutateRequest(ctx, store.RequestTarget{
		Action: "create", Actor: domain.RequestOwner,
	}, uuid.NewV4().String(), store.RequestInput{ProjectID: proj.ID, Goal: "Produce verified standalone artifact"})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(reqRes.Body, &req)
	if _, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{
		Title: "Verified Release Note",
		Spec: &domain.TaskSpec{
			Subject: "release note", ExpectedResult: "validated markdown",
			DeliverableKind: domain.DeliverableKindArtifact, DeliveryTarget: domain.DeliveryTargetLocal,
			AcceptanceCriteria: "contains VERIFIED_TOKEN", VerificationMethod: "trusted artifact verifier",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	_ = json.Unmarshal(cardRes.Body, &card)
	devRes, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: card.Version})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(devRes.Body, &card)

	fakeBin := filepath.Join(verifierDir, "fake-agent")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- ephemeral fake agent executable for runtime snapshot test
	if err := os.Chmod(fakeBin, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(ownerDir, "tok")
	if _, err := local.InitToken(tokenFile); err != nil {
		t.Fatal(err)
	}
	checkSpec := app.DeliveryUnitCheckSpec{Command: []string{verifierScript}, Isolation: acp.DeliveryCheckIsolationExternal}
	rawChecksCfg := &acp.DeliveryChecksConfig{
		Default:        "art_verify",
		TimeoutSeconds: 15,
		Checks:         map[string]acp.DeliveryCheck{"art_verify": {Command: []string{verifierScript}, Isolation: acp.DeliveryCheckIsolationExternal}},
	}
	rt, err := app.NewACPRuntime(ctx, s, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, uuid.NewV4().String(), true, acp.Config{
		Artelctl: fakeBin,
		Projects: map[string]acp.Project{
			proj.ID: {
				Coordinator:    acp.Profile{Command: []string{fakeBin}, Home: coordHome, Model: "m"},
				Developer:      acp.Profile{Command: []string{fakeBin}, Home: devHome, Model: "m"},
				DeliveryChecks: rawChecksCfg,
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewACPRuntime for non-git artifact verifier: %v", err)
	}
	digest := app.AcceptanceCheckConfigDigest(checkSpec, 15*time.Second)
	return &artifactVerifierFixture{
		s: s, ws: ws, proj: proj, req: req, card: card,
		workers:   &app.ACPWorkers{Database: s, Runtime: rt, Paths: local.Paths{DataDir: dataDir, TokenFile: tokenFile}},
		snap:      rt.Snapshot(),
		rawChecks: rawChecksCfg,
		checkGuard: &store.RequestCommitGuard{AcceptancePolicy: &store.AcceptanceCheckPolicy{
			Profiles: map[string]bool{"art_verify": true}, ProfileDigests: map[string]string{"art_verify": digest},
		}},
	}
}

func (f *artifactVerifierFixture) runAndExecuteArtifactCheck(t *testing.T, actor string) {
	t.Helper()
	ctx := t.Context()
	if _, err := f.s.MutateRequestVerified(ctx, store.RequestTarget{
		Action: "card-run-checks", Actor: actor, RequestID: f.req.ID, CardID: f.card.ID,
	}, uuid.NewV4().String(), store.RequestInput{}, f.checkGuard); err != nil {
		t.Fatalf("card-run-checks artifact: %v", err)
	}
	var chk *store.ClaimedAcceptanceCheck
	for range 3 {
		claimed, err := f.s.ClaimProjectWork(ctx, f.proj.ID, store.ProjectWorkClaimOptions{MaxConcurrent: 2})
		if err != nil {
			t.Fatalf("ClaimProjectWork: %v", err)
		}
		if claimed == nil {
			break
		}
		if claimed.AcceptanceCheck != nil {
			chk = claimed.AcceptanceCheck
			break
		}
		if claimed.Assignment != nil {
			if err := f.s.StartACPPrompt(ctx, claimed.Assignment, "s-coord", "k"); err != nil {
				t.Fatal(err)
			}
			if err := f.s.FinishACP(ctx, claimed.Assignment, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	if chk == nil || chk.ArtifactDigest == "" {
		t.Fatalf("expected claimed artifact acceptance check, got %+v", chk)
	}
	if err := f.workers.ExecuteClaimedAcceptanceCheckForTest(ctx, f.snap, chk, f.rawChecks); err != nil {
		t.Fatalf("execute artifact check: %v", err)
	}
}

// Observable failure (Navigator Finding #5): a standalone artifact card on a
// project with a configured kind=artifact acceptance check MUST NOT silently
// auto-pass; accept must fail closed until the trusted verifier passes on the
// exact (result_version, artifact_digest).
func TestTaskResultV1StandaloneArtifactMandatoryVerifierCheck(t *testing.T) {
	ctx := t.Context()
	f := setupStandaloneArtifactVerifierFixture(t)

	sub1, err := f.ws.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: f.card.ID, RequestID: f.req.ID, CardID: f.card.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ExpectedVersion: f.card.Version,
		ArtifactContent: "# Draft Note\nmissing token\n", Evidence: "initial draft",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(sub1.Body, &f.card)

	if _, err := f.ws.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: f.req.ID, CardID: f.card.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: f.card.Version, Reason: "premature accept",
	}); err == nil {
		t.Fatal("expected artifact accept without passing kind=artifact acceptance check to fail closed")
	}

	f.runAndExecuteArtifactCheck(t, domain.Coordinator)
	snap1Val, err := f.s.ReadRequest(ctx, store.RequestTarget{Action: "card-checks", Actor: domain.RequestOwner, RequestID: f.req.ID, CardID: f.card.ID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if snap1 := snap1Val.(domain.CardAcceptanceSnapshot); snap1.AcceptanceStatus != domain.AcceptanceStatusChecksFailed {
		t.Fatalf("expected artifact check v1 failed, got %+v", snap1)
	}

	rewRes, err := f.ws.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: f.req.ID, CardID: f.card.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: f.card.Version, Reason: "add VERIFIED_TOKEN",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(rewRes.Body, &f.card)
	sub2, err := f.ws.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: f.card.ID, RequestID: f.req.ID, CardID: f.card.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: f.card.Version,
		ArtifactContent: "# Release Note\nVERIFIED_TOKEN\n", Evidence: "added required token",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(sub2.Body, &f.card)
	// Ordinary AcceptanceCheckFailed on v1 must NOT hard-block the card, so the
	// coordinator itself can autonomously queue checks on v2 without owner unblock!
	f.runAndExecuteArtifactCheck(t, domain.Coordinator)

	accRes, err := f.ws.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: f.req.ID, CardID: f.card.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: f.card.Version, Reason: "verifier passed",
	})
	if err != nil {
		t.Fatalf("expected artifact accept to succeed after kind=artifact verifier passed: %v", err)
	}
	_ = json.Unmarshal(accRes.Body, &f.card)
	if f.card.State != "done" {
		t.Fatalf("expected artifact card state=done after verified accept, got %q", f.card.State)
	}
}

// Observable failure (Navigator Finding #4): an artifact task C depending on
// accepted Git task B MUST read an isolated read-only snapshot exported from
// B's exact accepted head_revision, immune to later uncommitted drift in B's
// live worktree and unable to mutate B's worktree.
func TestTaskResultV1ArtifactSnapshotImmuneToUpstreamWorktreeDrift(t *testing.T) {
	ctx := t.Context()
	f := setupTaskResultMRFixture(t, "Verify artifact snapshot isolation from drifted upstream worktree")
	cardB := f.addMRCard("Task B code", nil)
	cardB, revB := f.commitAndAcceptMRCard(cardB, "service.txt", "accepted_v1_exact\n")

	wsB, ok, err := f.store.CardWorkspace(ctx, cardB.ID)
	if err != nil || !ok {
		t.Fatalf("CardWorkspace(B): ok=%v err=%v", ok, err)
	}
	dirtyPath := filepath.Join(wsB.WorktreePath, "service.txt")
	if err := os.WriteFile(dirtyPath, []byte("DIRTY_UNCOMMITTED_DRIFT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsB.WorktreePath, "stray_untracked.txt"), []byte("untracked\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cardCRes, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, RequestID: f.requestID,
	}, uuid.NewV4().String(), store.RequestInput{
		Title: "Task C artifact", DependsOn: []string{cardB.ID},
		Spec: &domain.TaskSpec{
			Subject: "audit", ExpectedResult: "report", DeliverableKind: domain.DeliverableKindArtifact,
			DeliveryTarget: domain.DeliveryTargetLocal, AcceptanceCriteria: "exact snapshot", VerificationMethod: "review",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var cardC domain.RequestCard
	_ = json.Unmarshal(cardCRes.Body, &cardC)

	inputs, err := f.store.LoadArtifactTurnInputs(ctx, f.requestID, cardC.ID)
	if err != nil || len(inputs.GitDeps) != 1 || inputs.GitDeps[0].HeadRevision != revB {
		t.Fatalf("LoadArtifactTurnInputs(C): inputs=%+v err=%v", inputs, err)
	}

	snapDir, cleanup, err := app.ExportArtifactSnapshotForTest(ctx, f.store, f.dataDir, f.requestID, cardC.ID)
	if err != nil {
		t.Fatalf("ExportArtifactSnapshotForTest: %v", err)
	}
	defer cleanup()

	if snapDir == wsB.WorktreePath {
		t.Fatalf("artifact snapshot MUST NOT reuse B's live worktree path %q", snapDir)
	}
	if _, err := os.Stat(filepath.Join(snapDir, ".git")); !os.IsNotExist(err) {
		t.Fatalf("artifact snapshot MUST NOT contain .git, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(snapDir, "stray_untracked.txt")); !os.IsNotExist(err) {
		t.Fatalf("artifact snapshot MUST NOT contain untracked files from B's worktree")
	}
	// #nosec G304 -- reading ephemeral test snapshot file created in this test
	got, err := os.ReadFile(filepath.Join(snapDir, "service.txt"))
	if err != nil || string(got) != "accepted_v1_exact\n" {
		t.Fatalf("expected exact accepted commit tree content, got %q err=%v", string(got), err)
	}
	info, err := os.Stat(filepath.Join(snapDir, "service.txt"))
	if err != nil || info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("expected read-only snapshot file, got perm=%o err=%v", info.Mode().Perm(), err)
	}
	// #nosec G304 -- reading ephemeral test worktree file created in this test
	if liveB, err := os.ReadFile(dirtyPath); err != nil || string(liveB) != "DIRTY_UNCOMMITTED_DRIFT\n" {
		t.Fatalf("expected B's worktree to remain untouched, got %q err=%v", string(liveB), err)
	}
}

func setupNonGitArtifactChainForTest(t *testing.T) (s *store.Store, ws *app.RequestWorkspaces, dataDir, nonGitDir, reqID string, cardA, cardB domain.RequestCard) {
	t.Helper()
	ctx := t.Context()
	base := t.TempDir()
	dataDir = filepath.Join(base, "data")
	nonGitDir = filepath.Join(base, "nongit")
	for _, d := range []string{dataDir, nonGitDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(nonGitDir, "brief.txt"), []byte("shared brief\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var err error
	s, err = store.Open(ctx, filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	noneMode := domain.ProjectWorkspaceModeNone
	projRes, err := app.New(s).Execute(ctx, uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: ptr("NonGitIsolation"), RootPath: &nonGitDir, WorkspaceMode: &noneMode,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	_ = json.Unmarshal(projRes.Body, &proj)
	ws = app.NewRequestWorkspaces(s, dataDir)
	reqRes, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "Ordered artifact chain in non-Git project",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(reqRes.Body, &req)
	reqID = req.ID
	if _, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	spec := &domain.TaskSpec{
		Subject: "artifact", ExpectedResult: "report", DeliverableKind: domain.DeliverableKindArtifact,
		DeliveryTarget: domain.DeliveryTargetLocal, AcceptanceCriteria: "verified", VerificationMethod: "review",
	}
	cARes, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{
		Title: "Artifact A", Spec: spec,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(cARes.Body, &cardA)
	cBRes, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{
		Title: "Artifact B", DependsOn: []string{cardA.ID}, Spec: spec,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(cBRes.Body, &cardB)
	return s, ws, dataDir, nonGitDir, reqID, cardA, cardB
}

// Observable failure (Revmux #6, #7, #10, #36 & #42):
//  1. Non-Git (workspace_mode=none) coordinator AND developer turns run via the
//     worker dispatcher in isolated ephemeral per-turn directories so coordinator
//     or sibling scratch edits never mutate the shared root or leak to later turns.
//  2. Accepted upstream artifact dependencies are mounted under read-only 0500
//     directories (blocking unlink/rename replacement) and cleaned up cleanly.
//  3. A planned Git card with unaccepted dependencies uses the request workspace
//     for message-only directed turns without failing PrepareCard.
func assertNonGitCoordinatorAndDevIsolation(
	t *testing.T, s *store.Store, dataDir, nonGitDir, profHome, reqID, cardAID string,
) {
	t.Helper()
	ctx := t.Context()
	// Coordinator turn runs in an isolated snapshot; scratch files must NOT mutate nonGitDir or leak to card A!
	coordDir, cleanupCoord, err := app.PrepareNonGitArtifactWorkspaceForTest(ctx, s, dataDir, nonGitDir, profHome, reqID, domain.Coordinator)
	if err != nil {
		t.Fatalf("coordinator non-Git workspace: %v", err)
	}
	if coordDir == nonGitDir {
		t.Fatalf("expected isolated per-turn dir for non-Git coordinator, got shared root %q", coordDir)
	}
	if err := os.WriteFile(filepath.Join(coordDir, "coord_scratch.txt"), []byte("coord private\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanupCoord()
	if _, err := os.Stat(filepath.Join(nonGitDir, "coord_scratch.txt")); !os.IsNotExist(err) {
		t.Fatal("coordinator scratch file leaked into shared non-Git project root")
	}

	// Card A runs in an isolated dir; scratch edits inside it must NOT touch nonGitDir and must NOT see coord_scratch.txt!
	turnADir, cleanupA, err := app.PrepareNonGitArtifactWorkspaceForTest(ctx, s, dataDir, nonGitDir, profHome, reqID, cardAID)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupA()
	if turnADir == nonGitDir {
		t.Fatalf("expected isolated per-turn dir for non-Git card A, got shared root %q", turnADir)
	}
	if _, err := os.Stat(filepath.Join(turnADir, "coord_scratch.txt")); !os.IsNotExist(err) {
		t.Fatal("coordinator scratch file leaked into developer A turn snapshot")
	}
	if err := os.WriteFile(filepath.Join(turnADir, "brief.txt"), []byte("scratch mutation by A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- reading test fixture file
	if orig, err := os.ReadFile(filepath.Join(nonGitDir, "brief.txt")); err != nil || string(orig) != "shared brief\n" {
		t.Fatalf("expected shared project root untouched by A's scratch edit, got %q err=%v", string(orig), err)
	}
}

func assertNonGitReadOnlyDepMountAndCleanup(
	t *testing.T, s *store.Store, dataDir, nonGitDir, profHome, reqID, cardAID, cardBID string,
) {
	t.Helper()
	// Card B receives brief.txt + read-only 0500 dir deps/artifacts/<cardA>/ (blocking unlink/rename replacement) and clean removal!
	turnBDir, cleanupB, err := app.PrepareNonGitArtifactWorkspaceForTest(t.Context(), s, dataDir, nonGitDir, profHome, reqID, cardBID)
	if err != nil {
		t.Fatal(err)
	}
	depDir := filepath.Join(turnBDir, "deps", "artifacts", cardAID)
	artPath := filepath.Join(depDir, "artifact")
	metaPath := filepath.Join(depDir, "artifact.meta.json")
	// #nosec G304 -- reading ephemeral test snapshot file
	artGot, err := os.ReadFile(artPath)
	if err != nil || string(artGot) != "# Artifact A v1\nfindings=42\n" {
		t.Fatalf("expected accepted Artifact A mounted in B's workspace, got %q err=%v", string(artGot), err)
	}
	if dirInfo, err := os.Stat(depDir); err != nil || dirInfo.Mode().Perm()&0o222 != 0 {
		t.Fatalf("expected read-only 0500 artifact dependency directory, perm=%o err=%v", dirInfo.Mode().Perm(), err)
	}
	if err := os.Remove(artPath); err == nil {
		t.Fatal("expected unlinking read-only dependency artifact inside 0500 dir to fail")
	}
	// #nosec G304 -- reading ephemeral test metadata file
	metaRaw, err := os.ReadFile(metaPath)
	if err != nil || !strings.Contains(string(metaRaw), `"result_version": 1`) || !strings.Contains(string(metaRaw), cardAID) {
		t.Fatalf("expected artifact.meta.json with result_version=1 and cardA ID, got %q err=%v", string(metaRaw), err)
	}
	cleanupB()
	if _, err := os.Stat(turnBDir); !os.IsNotExist(err) {
		t.Fatalf("expected removeReadOnlyTree cleanup to delete 0500 snapshot tree, stat err=%v", err)
	}
}

func TestTaskResultV1NonGitIsolatedWorkspaceAndArtifactDepsSnapshot(t *testing.T) {
	ctx := t.Context()
	s, ws, dataDir, nonGitDir, reqID, cardA, cardB := setupNonGitArtifactChainForTest(t)
	profHome := filepath.Join(t.TempDir(), "prof-home")
	if err := os.MkdirAll(profHome, 0o700); err != nil {
		t.Fatal(err)
	}
	assertNonGitCoordinatorAndDevIsolation(t, s, dataDir, nonGitDir, profHome, reqID, cardA.ID)

	// Submit and accept Artifact A.
	devA, _ := ws.MutateRequest(ctx, store.RequestTarget{Action: "move", Actor: cardA.ID, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), store.RequestInput{
		State: "development", ExpectedVersion: cardA.Version,
	})
	_ = json.Unmarshal(devA.Body, &cardA)
	subA, _ := ws.MutateRequest(ctx, store.RequestTarget{Action: "move", Actor: cardA.ID, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ArtifactContent: "# Artifact A v1\nfindings=42\n", Evidence: "A verified",
	})
	_ = json.Unmarshal(subA.Body, &cardA)
	if _, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardA.Version, Reason: "accept A",
	}); err != nil {
		t.Fatal(err)
	}
	assertNonGitReadOnlyDepMountAndCleanup(t, s, dataDir, nonGitDir, profHome, reqID, cardA.ID, cardB.ID)

	// Verify planned Git card with dependencies_ready=false uses request workspace instead of failing PrepareCard (#7).
	gitFx := setupTaskResultMRFixture(t, "Verify planned dependent Git card message-only turn workspace")
	parentGit := gitFx.addMRCard("Parent Git", nil)
	childGit := gitFx.addMRCard("Child Git Waiting", []string{parentGit.ID})
	childPath, cleanupChild, err := app.PrepareTaskResultOrRequestWorkspaceForTest(ctx, gitFx.store, gitFx.workspaces, gitFx.dataDir, gitFx.repoDir, gitFx.requestID, childGit.ID)
	if err != nil {
		t.Fatalf("expected planned Git card with unaccepted dependency to prepare request workspace cleanly, got %v", err)
	}
	if cleanupChild != nil {
		cleanupChild()
	}
	if strings.Contains(filepath.Base(childPath), "task-"+childGit.ID) {
		t.Fatalf("planned unready Git card must not pin per-card worktree early, got %q", childPath)
	}
}
