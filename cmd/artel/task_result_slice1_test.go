package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

type slice1CLIEnv struct {
	s       *store.Store
	ws      *app.RequestWorkspaces
	repoDir string
	baseSHA string
	tokFile string
	req     domain.Request
}

func setupSlice1CLIEnv(t *testing.T) slice1CLIEnv {
	t.Helper()
	ctx := t.Context()
	repoDir, baseSHA := initTempGitRepoForArtelTest(t)
	dataDir := t.TempDir()
	s, err := store.Open(ctx, filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ws := app.NewRequestWorkspaces(s, dataDir)
	svc := app.New(s)

	tokFile, token := writePrivateOwnerToken(t)
	inner := api.New(ctx, s, api.WithRequestWorkspaces(ws))
	var protected http.Handler
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protected.ServeHTTP(w, r)
	}))
	protected = api.Protect(token, srv.Listener.Addr().String(), inner)
	t.Cleanup(srv.Close)

	origDiscover := discoverArtelDaemon
	t.Cleanup(func() { discoverArtelDaemon = origDiscover })
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) {
		return localtest.Daemon(t, srv.URL), nil
	}

	projName := "tr-cli-demo"
	projRes, err := svc.Execute(ctx, uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	reqRes, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "Deliver independent tasks A and D", ProtocolVersion: domain.RequestProtocolTaskResult,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(reqRes.Body, &req)
	if _, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	return slice1CLIEnv{s: s, ws: ws, repoDir: repoDir, baseSHA: baseSHA, tokFile: tokFile, req: req}
}

func (e slice1CLIEnv) addAndCommitCard(t *testing.T, title, file, content string) (domain.RequestCard, string) {
	t.Helper()
	ctx := t.Context()
	res, err := e.ws.MutateRequest(ctx, store.RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: e.req.ID}, uuid.NewV4().String(), store.RequestInput{
		Title: title,
		Spec: &domain.TaskSpec{
			Subject:            title,
			DeliverableKind:    domain.DeliverableKindGit,
			DeliveryTarget:     domain.DeliveryTargetLocal,
			ExpectedResult:     "Commit " + file,
			AcceptanceCriteria: file + " verified",
			VerificationMethod: "git diff",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var c domain.RequestCard
	_ = json.Unmarshal(res.Body, &c)
	c = e.move(t, c.ID, c.ID, store.RequestInput{State: "development", ExpectedVersion: 1})
	cws, ok, err := e.s.CardWorkspace(ctx, c.ID)
	if err != nil || !ok {
		t.Fatalf("CardWorkspace(%s): ok=%v err=%v", c.ID, ok, err)
	}
	if err := os.WriteFile(filepath.Join(cws.WorktreePath, file), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, cws.WorktreePath, "add", file)
	runGitInDir(t, cws.WorktreePath, "commit", "-m", title)
	return c, runGitInDir(t, cws.WorktreePath, "rev-parse", "HEAD")
}

func (e slice1CLIEnv) move(t *testing.T, actor, cardID string, in store.RequestInput) domain.RequestCard {
	t.Helper()
	res, err := e.ws.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: actor, RequestID: e.req.ID, CardID: cardID}, uuid.NewV4().String(), in)
	if err != nil {
		t.Fatalf("move %s (%s/%s): %v", cardID, in.State, in.ReviewAction, err)
	}
	var c domain.RequestCard
	_ = json.Unmarshal(res.Body, &c)
	return c
}

// Observable failure: for a task_result_v1 request with independent tasks #A
// and #D, `artel diff #A` must show strictly A's isolated diff without D's
// files and `artel accept #A` must succeed BEFORE sibling D finishes and BEFORE
// the parent request closes. Once both tasks finish and the multi-deliverable
// request closes without a single combined SHA, `artel accept #<request>` must
// guide the owner to accept each task separately instead of merging one branch.
func TestArtelDiffAndAcceptTaskResultV1IndependentDeliverables(t *testing.T) {
	env := setupSlice1CLIEnv(t)
	cardA, shaA := env.addAndCommitCard(t, "Task A", "only_a.txt", "hello from A\n")
	cardD, shaD := env.addAndCommitCard(t, "Task D", "only_d.txt", "hello from D\n")

	cardA = env.move(t, cardA.ID, cardA.ID, store.RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA})
	cardA = env.move(t, domain.Coordinator, cardA.ID, store.RequestInput{State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "A verified"})

	numA := strconv.FormatInt(cardA.ShortID, 10)
	numD := strconv.FormatInt(cardD.ShortID, 10)
	numReq := strconv.FormatInt(env.req.ShortID, 10)

	var out, errOut bytes.Buffer
	if rc := diffCmd([]string{"--token-file", env.tokFile, "#" + numA}, &out, &errOut); rc != 0 ||
		!strings.Contains(out.String(), "only_a.txt") || strings.Contains(out.String(), "only_d.txt") {
		t.Fatalf("unexpected diff #%s rc=%d out=%q err=%q", numA, rc, out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	if rc := acceptCmd([]string{"--root", env.repoDir, "--token-file", env.tokFile, "#" + numA}, &out, &errOut); rc != 0 ||
		!strings.Contains(out.String(), "git -C "+shellQuote(env.repoDir)+" merge --ff-only "+shaA) {
		t.Fatalf("unexpected accept #%s rc=%d out=%q err=%q", numA, rc, out.String(), errOut.String())
	}
	if curHead := runGitInDir(t, env.repoDir, "rev-parse", "HEAD"); curHead != env.baseSHA {
		t.Fatalf("artel accept mutated HEAD: %s -> %s", env.baseSHA, curHead)
	}

	out.Reset()
	errOut.Reset()
	if rc := acceptCmd([]string{"--root", env.repoDir, "--token-file", env.tokFile, "#" + numD}, &out, &errOut); rc == 0 {
		t.Fatalf("expected accept #%s to fail before D is accepted, out=%q", numD, out.String())
	}

	cardD = env.move(t, cardD.ID, cardD.ID, store.RequestInput{State: "review", ExpectedVersion: cardD.Version, Revision: shaD})
	cardD = env.move(t, domain.Coordinator, cardD.ID, store.RequestInput{State: "review", ExpectedVersion: cardD.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "D verified"})
	if _, err := env.ws.MutateRequest(t.Context(), store.RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: env.req.ID}, uuid.NewV4().String(), store.RequestInput{
		Verification: "A and D verified",
		Summary:      "Completed A and D independently.",
		CardVersions: []string{fmt.Sprintf("%s@%d", cardA.ID, cardA.Version), fmt.Sprintf("%s@%d", cardD.ID, cardD.Version)},
	}); err != nil {
		t.Fatalf("close request: %v", err)
	}

	out.Reset()
	errOut.Reset()
	if rc := acceptCmd([]string{"--root", env.repoDir, "--token-file", env.tokFile, "#" + numD}, &out, &errOut); rc != 0 ||
		!strings.Contains(out.String(), "git -C "+shellQuote(env.repoDir)+" merge --ff-only "+shaD) {
		t.Fatalf("unexpected accept #%s rc=%d out=%q err=%q", numD, rc, out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	if rc := acceptCmd([]string{"--root", env.repoDir, "--token-file", env.tokFile, "#" + numReq}, &out, &errOut); rc == 0 ||
		!strings.Contains(errOut.String(), numA) || !strings.Contains(errOut.String(), numD) {
		t.Fatalf("expected per-task accept hints for #%s and #%s, rc=%d err=%q", numA, numD, rc, errOut.String())
	}
}
