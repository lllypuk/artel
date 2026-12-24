package main

import (
	"bytes"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/domain"
)

func assertPlanCLIArgErrorsAndHelp(t *testing.T, env *requestCLIEnv, grantCoord, c1ID string) {
	t.Helper()
	// Omitting --expected-version must fail with exit 2 rather than defaulting to 0.
	if _, errText := env.runAgent(grantCoord, 2, "save-plan", "--text", "Missing version", "--card", c1ID); !strings.Contains(errText, "--expected-version") {
		t.Fatalf("expected --expected-version error, got %s", errText)
	}
	env.runAgent(grantCoord, 2, "save-plan", "--expected-version", "-1", "--text", "Neg", "--card", c1ID)
	env.runAgent(grantCoord, 2, "save-plan", "--expected-version", "0", "--text", "   ", "--card", c1ID)
	env.runAgent(grantCoord, 2, "save-plan", "--expected-version", "0", "--text", "No cards")
	env.runAgent(grantCoord, 2, "save-plan", "--expected-version", "0", "--text", "Dup", "--card", c1ID, "--card", c1ID)
	env.runAgent(grantCoord, 2, "plan", "--version", "0")
	env.runAgent(grantCoord, 2, "plan", "--version", "-1")

	for _, cmd := range []struct {
		args  []string
		wants []string
	}{
		{[]string{"requests", "plan", "--help"}, []string{"--version", "current is null"}},
		{[]string{"requests", "save-plan", "--help"}, []string{"--expected-version", "--card", "--request-id", "does not approve"}},
	} {
		var out, errOut bytes.Buffer
		if code := run(cmd.args, &out, &errOut); code != 0 {
			t.Fatalf("%v exit=%d err=%s", cmd.args, code, errOut.String())
		}
		assertContainsAll(t, strings.Join(cmd.args, " "), out.String(), cmd.wants...)
	}
}

func assertPlanCLIViewV2(t *testing.T, raw string, c1, c2, c3 domain.RequestCard, checkNoPrivate bool) {
	t.Helper()
	view := mustUnmarshalJSON[domain.RequestPlanView](t, raw)
	wantDiff := domain.RequestPlanDiff{
		FromVersion:    1,
		ToVersion:      2,
		TextChanged:    true,
		AddedCardIDs:   []string{c3.ID},
		RemovedCardIDs: []string{c1.ID},
		ChangedDependsOn: []domain.RequestPlanCardDepsChange{
			{CardID: c2.ID, Before: []string{c1.ID}, After: []string{}},
		},
	}
	wantV1Cards := []domain.RequestPlanCard{
		{CardID: c1.ID, DependsOn: []string{}},
		{CardID: c2.ID, DependsOn: []string{c1.ID}},
	}
	if view.Current == nil || view.Previous == nil || view.Diff == nil ||
		view.Current.Version != 2 || view.Previous.Version != 1 ||
		!reflect.DeepEqual(view.Previous.Cards, wantV1Cards) ||
		!reflect.DeepEqual(*view.Diff, wantDiff) {
		t.Fatalf("unexpected v2 plan view: %+v", view)
	}
	if checkNoPrivate {
		for _, secret := range []string{"Private Card 1", "Updated Private Card 2", "Private Card 3", `"title"`, `"state"`, `"consultation"`} {
			if strings.Contains(raw, secret) {
				t.Fatalf("developer plan CLI output leaked %q: %s", secret, raw)
			}
		}
	}
}

func assertPlanCLIAuthAndForeignRejections(
	t *testing.T,
	env *requestCLIEnv,
	reqA, reqB domain.Request,
	c1, cB domain.RequestCard,
	grantCoord, grantDev string,
) {
	t.Helper()
	// Developer write on own request -> HTTP 403.
	if _, errText := env.runAgent(grantDev, 1, "save-plan", "--expected-version", "2", "--text", "Dev write", "--card", c1.ID); !strings.Contains(errText, "HTTP 403") {
		t.Fatalf("expected HTTP 403 for developer save-plan, got %s", errText)
	}
	// Owner write -> HTTP 403.
	if _, errText := env.runOwner(1, "save-plan", "--request", reqA.ID, "--expected-version", "2", "--text", "Owner write", "--card", c1.ID); !strings.Contains(errText, "HTTP 403") {
		t.Fatalf("expected HTTP 403 for owner save-plan, got %s", errText)
	}
	// Foreign request read and write with reqA coordinator and developer grants -> HTTP 401.
	for _, grant := range []string{grantCoord, grantDev} {
		if _, errText := env.runAgent(grant, 1, "plan", "--request", reqB.ID); !strings.Contains(errText, "HTTP 401") {
			t.Fatalf("expected HTTP 401 for foreign plan read, got %s", errText)
		}
		if _, errText := env.runAgent(grant, 1, "save-plan", "--request", reqB.ID, "--expected-version", "0", "--text", "Foreign", "--card", cB.ID); !strings.Contains(errText, "HTTP 401") {
			t.Fatalf("expected HTTP 401 for foreign save-plan, got %s", errText)
		}
	}
	// Foreign card UUID inside reqA -> HTTP 404.
	if _, errText := env.runAgent(grantCoord, 1, "save-plan", "--expected-version", "2", "--text", "Foreign card", "--card", cB.ID); !strings.Contains(errText, "HTTP 404") {
		t.Fatalf("expected HTTP 404 for foreign card, got %s", errText)
	}
}

// Observable failure: CLI callers need real loopback HTTP/CLI commands for
// reading and saving versioned plans with explicit expected_version (including 0),
// safe conflict diagnostics carrying current_version (including 0) without
// echoing arbitrary response text, idempotent replay across session switches,
// ended-claim rejection, observable 403/401/404 denials, and continuation by
// the same developer participant across a session switch and restart (reading
// v1 in session 1, losing old claim access, and reading v2 + diff under a new
// active claim in session 2 without seeing stale v1 or private card fields).
// Coverage gap: store/API tests do not exercise artelctl flag parsing, grant
// claim propagation, or stderr conflict formatting, and checking v2 only with a
// different developer in its first session would miss regressions in returning
// developer session continuation across v1 -> v2 and daemon restart.
func TestRequestPlanCLIEndToEndSessionsConflictsAndIsolation(t *testing.T) {
	env := newRequestCLIEnv(t)
	proj := env.createProject("plan-cli")
	reqA := env.createRequest(proj.ID, "Plan CLI request A")
	reqB := env.createRequest(proj.ID, "Plan CLI request B")

	coordA1, grantCoord1 := env.claimGrantFile(proj.ID, reqA.ID, domain.Coordinator, "sess-cli-coord-1", "coord-a1.grant")
	coordB1, grantCoordB := env.claimGrantFile(proj.ID, reqB.ID, domain.Coordinator, "sess-cli-b-1", "coord-b1.grant")

	env.runAgent(grantCoord1, 0, "start")
	env.runAgent(grantCoordB, 0, "start")
	c1Raw, _ := env.runAgent(grantCoord1, 0, "add-card", "--title", "Private Card 1")
	c1 := mustUnmarshalJSON[domain.RequestCard](t, c1Raw)
	c2Raw, _ := env.runAgent(grantCoord1, 0, "add-card", "--title", "Private Card 2", "--depends-on", c1.ID, "--consultation")
	c2 := mustUnmarshalJSON[domain.RequestCard](t, c2Raw)
	cBRaw, _ := env.runAgent(grantCoordB, 0, "add-card", "--title", "Foreign Card B")
	cB := mustUnmarshalJSON[domain.RequestCard](t, cBRaw)
	if err := env.store.FinishACP(t.Context(), coordB1, ""); err != nil {
		t.Fatal(err)
	}

	assertPlanCLIArgErrorsAndHelp(t, env, grantCoord1, c1.ID)

	// Before any saved version, plan returns current: null.
	emptyRaw, _ := env.runAgent(grantCoord1, 0, "plan")
	emptyView := mustUnmarshalJSON[domain.RequestPlanView](t, emptyRaw)
	if emptyView.RequestID != reqA.ID || emptyView.Current != nil || emptyView.Previous != nil || emptyView.Diff != nil {
		t.Fatalf("unexpected empty plan view: %+v", emptyView)
	}

	// Wrong expected_version=1 before v1 exists reports safe conflict with current_version=0.
	if _, errText := env.runAgent(grantCoord1, 1, "save-plan", "--expected-version", "1", "--text", "Too early", "--card", c1.ID); !strings.Contains(errText, "HTTP 409") || !strings.Contains(errText, "current_version=0") {
		t.Fatalf("expected 409 with current_version=0, got %s", errText)
	}

	// Save v1 with --expected-version 0 and explicit --request-id; c2 remains pending.
	key1 := uuid.NewV4().String()
	v1Raw, _ := env.runAgent(grantCoord1, 0, "save-plan", "--expected-version", "0", "--text", "Plan v1: c1 then c2.", "--card", c1.ID, "--card", c2.ID, "--request-id", key1)
	v1 := mustUnmarshalJSON[domain.RequestPlanVersion](t, v1Raw)
	if v1.Version != 1 || v1.Author != domain.Coordinator || len(v1.Cards) != 2 {
		t.Fatalf("unexpected v1: %+v", v1)
	}
	c2CheckRaw, _ := env.runAgent(grantCoord1, 0, "card", "--card", c2.ID)
	c2Check := mustUnmarshalJSON[domain.RequestCard](t, c2CheckRaw)
	if c2Check.State != "planned" || c2Check.Consultation != domain.CardConsultationPending || c2Check.Version != 1 {
		t.Fatalf("save-plan mutated consultation card: %+v", c2Check)
	}

	// Consult c2, finish coordA1, restart daemon -> ended claim1 fails 401 even on key1 replay.
	env.runAgent(grantCoord1, 0, "message", "--recipient", c2.ID, "--text", "Confirm deps")
	if err := env.store.FinishACP(t.Context(), coordA1, ""); err != nil {
		t.Fatal(err)
	}
	env.restartDaemon()
	assertPlanCLIStaleClaimRejected(t, env, env.rebindStaleGrant(grantCoord1), c1.ID, c2.ID, key1)

	// Developer c2 reads v1 in its first session (without private fields of c1)
	// and completes consultation; coordinator new session replays key1 and saves v2.
	dev2Turn1, grantDev2Session1 := env.claimGrantFile(proj.ID, reqA.ID, c2.ID, "sess-cli-dev2-1", "dev2-1.grant")
	assertPlanCLIDevReadsV1(t, env, grantDev2Session1, c1, c2)
	env.runAgent(grantDev2Session1, 0, "message", "--recipient", domain.Coordinator, "--text", "Decouple c2")
	if err := env.store.FinishACP(t.Context(), dev2Turn1, ""); err != nil {
		t.Fatal(err)
	}

	coordA2, grantCoord2 := env.claimGrantFile(proj.ID, reqA.ID, domain.Coordinator, "sess-cli-coord-2", "coord-a2.grant")
	c3 := runPlanCLIReplayV2AndConflict(t, env, grantCoord2, c1, c2, key1, v1)
	if err := env.store.FinishACP(t.Context(), coordA2, ""); err != nil {
		t.Fatal(err)
	}
	env.restartDaemon()

	assertPlanCLIAfterRestartAndRejections(t, env, proj.ID, reqA, reqB, c1, c2, c3, cB, dev2Turn1.Claim, env.rebindStaleGrant(grantDev2Session1))
}

func assertPlanCLIDevReadsV1(t *testing.T, env *requestCLIEnv, grantDev string, c1, c2 domain.RequestCard) {
	t.Helper()
	raw, _ := env.runAgent(grantDev, 0, "plan")
	view := mustUnmarshalJSON[domain.RequestPlanView](t, raw)
	wantV1Cards := []domain.RequestPlanCard{
		{CardID: c1.ID, DependsOn: []string{}},
		{CardID: c2.ID, DependsOn: []string{c1.ID}},
	}
	if view.Current == nil || view.Current.Version != 1 || view.Previous != nil || view.Diff != nil ||
		!reflect.DeepEqual(view.Current.Cards, wantV1Cards) {
		t.Fatalf("unexpected v1 developer view: %+v", view)
	}
	for _, secret := range []string{"Private Card 1", "Private Card 2", `"title"`, `"state"`, `"consultation"`} {
		if strings.Contains(raw, secret) {
			t.Fatalf("developer v1 plan output leaked %q: %s", secret, raw)
		}
	}
}

func assertPlanCLIStaleClaimRejected(t *testing.T, env *requestCLIEnv, staleGrant, c1ID, c2ID, key1 string) {
	t.Helper()
	if _, errText := env.runAgent(staleGrant, 1, "plan"); !strings.Contains(errText, "HTTP 401") {
		t.Fatalf("expected HTTP 401 for ended claim read, got %s", errText)
	}
	if _, errText := env.runAgent(staleGrant, 1, "save-plan", "--expected-version", "0", "--text", "Plan v1: c1 then c2.", "--card", c1ID, "--card", c2ID, "--request-id", key1); !strings.Contains(errText, "HTTP 401") {
		t.Fatalf("expected HTTP 401 for ended claim replay, got %s", errText)
	}
}

func runPlanCLIReplayV2AndConflict(
	t *testing.T,
	env *requestCLIEnv,
	grantCoord2 string,
	c1, c2 domain.RequestCard,
	key1 string,
	v1 domain.RequestPlanVersion,
) domain.RequestCard {
	t.Helper()
	v1ReplayRaw, _ := env.runAgent(grantCoord2, 0, "save-plan", "--expected-version", "0", "--text", "Plan v1: c1 then c2.", "--card", c1.ID, "--card", c2.ID, "--request-id", key1)
	if v1Replay := mustUnmarshalJSON[domain.RequestPlanVersion](t, v1ReplayRaw); !reflect.DeepEqual(v1Replay, v1) {
		t.Fatalf("replay mismatch:\ngot  %+v\nwant %+v", v1Replay, v1)
	}
	if _, errText := env.runAgent(grantCoord2, 1, "save-plan", "--expected-version", "0", "--text", "Mutated", "--card", c1.ID, "--card", c2.ID, "--request-id", key1); !strings.Contains(errText, "HTTP 409") || strings.Contains(errText, "current_version=") {
		t.Fatalf("unexpected idempotency conflict error: %s", errText)
	}

	env.runAgent(grantCoord2, 0, "approve-card", "--card", c2.ID, "--expected-version", "1", "--reason", "Decouple c2", "--title", "Updated Private Card 2", "--clear-depends-on")
	c3Raw, _ := env.runAgent(grantCoord2, 0, "add-card", "--title", "Private Card 3", "--depends-on", c1.ID, "--depends-on", c2.ID)
	c3 := mustUnmarshalJSON[domain.RequestCard](t, c3Raw)
	v2Raw, _ := env.runAgent(grantCoord2, 0, "save-plan", "--expected-version", "1", "--text", "Plan v2: c2 decoupled, c3 integrates.", "--card", c2.ID, "--card", c3.ID)
	if v2 := mustUnmarshalJSON[domain.RequestPlanVersion](t, v2Raw); v2.Version != 2 {
		t.Fatalf("unexpected v2: %+v", v2)
	}
	if _, errText := env.runAgent(grantCoord2, 1, "save-plan", "--expected-version", "1", "--text", "Stale write", "--card", c2.ID); !strings.Contains(errText, "HTTP 409") || !strings.Contains(errText, "current_version=2") {
		t.Fatalf("expected 409 with current_version=2, got %s", errText)
	}
	afterConflictRaw, _ := env.runAgent(grantCoord2, 0, "plan")
	assertPlanCLIViewV2(t, afterConflictRaw, c1, c2, c3, false)
	return c3
}

func assertPlanCLIAfterRestartAndRejections(
	t *testing.T,
	env *requestCLIEnv,
	projID string,
	reqA, reqB domain.Request,
	c1, c2, c3, cB domain.RequestCard,
	oldDev2Claim, staleGrantDev2 string,
) {
	t.Helper()
	// Developer c2's ended first-session claim is rejected after restart.
	if _, errText := env.runAgent(staleGrantDev2, 1, "plan"); !strings.Contains(errText, "HTTP 401") {
		t.Fatalf("expected HTTP 401 for ended developer claim read, got %s", errText)
	}

	ownerRaw, _ := env.runOwner(0, "plan", "--request", reqA.ID)
	assertPlanCLIViewV2(t, ownerRaw, c1, c2, c3, false)

	env.runOwner(0, "message", "--request", reqA.ID, "--recipient", domain.Coordinator, "--text", "wake coord")
	coordA3, grantCoord3 := env.claimGrantFile(projID, reqA.ID, domain.Coordinator, "sess-cli-coord-3", "coord-a3.grant")
	coordViewRaw, _ := env.runAgent(grantCoord3, 0, "plan")
	assertPlanCLIViewV2(t, coordViewRaw, c1, c2, c3, false)
	env.runAgent(grantCoord3, 0, "message", "--recipient", c2.ID, "--text", "read updated plan")
	if err := env.store.FinishACP(t.Context(), coordA3, ""); err != nil {
		t.Fatal(err)
	}

	// Same developer participant c2 returns in a new session with a fresh active claim.
	dev2Turn2, grantDev2Session2 := env.claimGrantFile(projID, reqA.ID, c2.ID, "sess-cli-dev2-2", "dev2-2.grant")
	if dev2Turn2.Claim == "" || dev2Turn2.Claim == oldDev2Claim {
		t.Fatalf("expected new active claim for returning developer c2, old=%q new=%q", oldDev2Claim, dev2Turn2.Claim)
	}
	devViewRaw, _ := env.runAgent(grantDev2Session2, 0, "plan")
	assertPlanCLIViewV2(t, devViewRaw, c1, c2, c3, true)
	v1SpecificRaw, _ := env.runAgent(grantDev2Session2, 0, "plan", "--version", "1")
	v1Specific := mustUnmarshalJSON[domain.RequestPlanView](t, v1SpecificRaw)
	if v1Specific.Current == nil || v1Specific.Current.Version != 1 || v1Specific.Previous != nil || v1Specific.Diff != nil {
		t.Fatalf("unexpected v1 specific CLI view: %+v", v1Specific)
	}
	if _, errText := env.runAgent(grantDev2Session2, 1, "save-plan", "--expected-version", "2", "--text", "Dev active claim write", "--card", c2.ID); !strings.Contains(errText, "HTTP 403") {
		t.Fatalf("expected HTTP 403 for active developer save-plan, got %s", errText)
	}
	env.runAgent(grantDev2Session2, 0, "message", "--recipient", domain.Coordinator, "--text", "plan v2 verified by c2")
	if err := env.store.FinishACP(t.Context(), dev2Turn2, ""); err != nil {
		t.Fatal(err)
	}

	_, grantCoord4 := env.claimGrantFile(projID, reqA.ID, domain.Coordinator, "sess-cli-coord-4", "coord-a4.grant")
	staticDevPath := env.home + "/private/static-dev2.grant"
	env.runOwner(0, "credential", "--request", reqA.ID, "--participant", c2.ID, "--output", staticDevPath)
	assertPlanCLIAuthAndForeignRejections(t, env, reqA, reqB, c1, cB, grantCoord4, staticDevPath)
}

// Observable failure: echoing arbitrary error bodies from HTTP responses into
// stderr could leak unexpected payloads or terminal escape sequences.
// Coverage gap: normal daemon responses only emit fixed domain.Error messages,
// so a synthetic server is needed to confirm plan CLI diagnostics stay fixed.
func TestRequestPlanCLIDoesNotEchoArbitraryServerErrorText(t *testing.T) {
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"conflict","message":"SECRET_PAYLOAD_\u001b[31mRAW","current_version":0}`))
	}))
	defer srv.Close()

	env := newRequestCLIEnv(t)
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	t.Setenv("ARTEL_TOKEN_FILE", "")
	t.Setenv("ARTEL_ENDPOINT", "")
	var out, errOut bytes.Buffer
	code := run([]string{
		"requests", "save-plan",
		"--endpoint", srv.URL,
		"--token-file", env.tokenPath,
		"--request", uuid.NewV4().String(),
		"--expected-version", "1",
		"--text", "Plan body",
		"--card", uuid.NewV4().String(),
	}, &out, &errOut)
	if code != 1 {
		t.Fatalf("expected exit 1, got %d out=%s err=%s", code, out.String(), errOut.String())
	}
	if strings.Contains(errOut.String(), "SECRET_PAYLOAD") || strings.Contains(errOut.String(), "\x1b") {
		t.Fatalf("stderr echoed arbitrary server response text: %q", errOut.String())
	}
	if !strings.Contains(errOut.String(), "plan version conflict (HTTP 409; current_version=0)") {
		t.Fatalf("expected safe conflict diagnostic with current_version=0, got %q", errOut.String())
	}
}
