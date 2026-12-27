package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

type externalCompletionCLIEnv struct {
	base              string
	endpoint          string
	tokenPath         string
	xdgConfigHome     string
	coordGrantPath    string
	rawCoordTokenPath string
	requestID         string
}

func setupExternalCompletionCLIEnv(t *testing.T) externalCompletionCLIEnv {
	t.Helper()
	base := t.TempDir()
	priv := filepath.Join(base, "private")
	projRoot := filepath.Join(base, "non-git-root")
	xdgConfigHome := filepath.Join(base, "xdg-config")
	xdgArtelDir := filepath.Join(xdgConfigHome, "artel")
	for _, dir := range []string{priv, projRoot, xdgArtelDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ownerToken := strings.Repeat("1", 64)
	tokenPath := filepath.Join(priv, "owner.token")
	if err := os.WriteFile(tokenPath, []byte(ownerToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Provision a valid owner token at the default XDG path as well so tests can verify
	// that ARTEL_REQUEST_CREDENTIAL_FILE never silently falls back to XDG owner credentials.
	if err := os.WriteFile(filepath.Join(xdgArtelDir, "local-owner.token"), []byte(ownerToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := store.Open(t.Context(), filepath.Join(base, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	srv := localtest.NewServer(t, nil)
	parsedURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = api.Protect(ownerToken, parsedURL.Host, api.New(t.Context(), s))
	t.Cleanup(srv.Close)

	projName := "CLI External Completion"
	projRes, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action:   app.CreateProject,
		Name:     &projName,
		RootPath: &projRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	reqRes, err := s.MutateRequest(t.Context(), store.RequestTarget{
		Action: "create", Actor: domain.RequestOwner,
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "CLI external completion scenario",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	claim, err := s.ClaimACP(t.Context(), proj.ID)
	if err != nil || claim == nil {
		t.Fatalf("claim coordinator: %+v %v", claim, err)
	}
	if err := s.StartACPPrompt(t.Context(), claim, uuid.NewV4().String(), "cli-test-profile"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(t.Context(), claim, "revmux limit reached"); err != nil {
		t.Fatal(err)
	}

	instance, err := s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	coordGrant := app.NewRequestCredential(ownerToken, instance, req.ID, domain.Coordinator)
	coordGrantPath := filepath.Join(priv, "coord.grant")
	grantBytes, err := json.Marshal(coordGrant)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(coordGrantPath, grantBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	rawCoordTokenPath := filepath.Join(priv, "coord-ext.token")
	if err := os.WriteFile(rawCoordTokenPath, []byte(coordGrant.Token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return externalCompletionCLIEnv{
		base:              base,
		endpoint:          srv.URL,
		tokenPath:         tokenPath,
		xdgConfigHome:     xdgConfigHome,
		coordGrantPath:    coordGrantPath,
		rawCoordTokenPath: rawCoordTokenPath,
		requestID:         req.ID,
	}
}

func (e externalCompletionCLIEnv) callOwner(t *testing.T, wantCode int, args ...string) (string, string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	full := append(append([]string{}, args...), "--endpoint", e.endpoint, "--token-file", e.tokenPath)
	if code := run(full, &outBuf, &errBuf); code != wantCode {
		t.Fatalf("artelctl %v: exit=%d want %d\nstdout=%s\nstderr=%s", args, code, wantCode, outBuf.String(), errBuf.String())
	}
	return outBuf.String(), errBuf.String()
}

func assertContainsAll(t *testing.T, label, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Fatalf("%s missing %q:\n%s", label, want, text)
		}
	}
}

func TestExternalCompletionCLIHelpAndValidation(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	var out, errOut bytes.Buffer
	if code := run([]string{"requests", "external-completion", "--help"}, &out, &errOut); code != 0 || errOut.Len() != 0 {
		t.Fatalf("help exit=%d err=%s", code, errOut.String())
	}
	assertContainsAll(t, "help", out.String(), "-assistance-source", "-revision")

	validID := uuid.NewV4().String()
	sha1 := strings.Repeat("a", 40)
	for _, badArgs := range [][]string{
		{"requests", "external-completion"},
		{"requests", "external-completion", "--request", "not-a-uuid", "--revision", sha1},
		{"requests", "external-completion", "--request", validID},
		{"requests", "external-completion", "--request", validID, "--revision", "shortsha"},
		{"requests", "external-completion", "--request", validID, "--revision", strings.Repeat("A", 40)},
		{"requests", "external-completion", "--request", validID, "--revision", sha1, "--assistance-source", ""},
		{"requests", "external-completion", "--request", validID, "--revision", sha1, "--assistance-source", "owner"},
		{"requests", "external-completion", "--request", validID, "--revision", sha1, "--agent-file", "/tmp/grant"},
		{"requests", "external-completion", "--request", validID, "--revision", sha1, "--request-id", "bad-uuid"},
		{"requests", "external-completion", "--request", validID, "--revision", sha1, "--endpoint", "http://example.invalid:7331"},
		{"requests", "external-completion", "--request", validID, "--revision", sha1, "extra"},
		{"stats", "request", "--request", validID, "--format", "yaml"},
		{"stats", "request", "--request", validID, "--format", ""},
		{"stats", "request", "--request", validID, "--json", "--format", "text"},
	} {
		out.Reset()
		errOut.Reset()
		if code := run(badArgs, &out, &errOut); code != 2 || out.Len() != 0 || errOut.Len() == 0 {
			t.Fatalf("%v: exit=%d out=%q err=%q", badArgs, code, out.String(), errOut.String())
		}
	}
}

func assertExternalCompletionRejectsParticipantEnv(t *testing.T, env externalCompletionCLIEnv, sha string) {
	t.Helper()
	cases := []struct {
		name      string
		tokenEnv  string
		extraArgs []string
	}{
		{
			name:     "grant env with ARTEL_TOKEN_FILE fallback",
			tokenEnv: env.tokenPath,
		},
		{
			name:     "grant env with XDG default owner token fallback",
			tokenEnv: "",
		},
		{
			name:      "grant env with explicit --token-file mixed credentials",
			tokenEnv:  "",
			extraArgs: []string{"--token-file", env.tokenPath},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", env.coordGrantPath)
			t.Setenv("ARTEL_TOKEN_FILE", tc.tokenEnv)
			t.Setenv("XDG_CONFIG_HOME", env.xdgConfigHome)
			t.Setenv("HOME", env.base)
			var outBuf, errBuf bytes.Buffer
			args := append([]string{
				"requests", "external-completion",
				"--endpoint", env.endpoint,
				"--request", env.requestID,
				"--revision", sha,
			}, tc.extraArgs...)
			if code := run(args, &outBuf, &errBuf); code != 2 || outBuf.Len() != 0 || !strings.Contains(errBuf.String(), "ARTEL_REQUEST_CREDENTIAL_FILE") {
				t.Fatalf("got exit=%d out=%q err=%q, want exit 2 rejecting ARTEL_REQUEST_CREDENTIAL_FILE", code, outBuf.String(), errBuf.String())
			}
		})
	}

	// Verify none of the rejected participant-env calls wrote an external completion.
	checkJSON, _ := env.callOwner(t, 0, "stats", "request", "--request", env.requestID)
	var checkRep store.RequestMetricsReport
	if err := json.Unmarshal([]byte(checkJSON), &checkRep); err != nil {
		t.Fatal(err)
	}
	if checkRep.ExternalCompletion != nil {
		t.Fatalf("rejected participant-env command mutated external_completion: %+v", checkRep.ExternalCompletion)
	}
}

func assertCLIStatsAfterExternalCompletion(t *testing.T, env externalCompletionCLIEnv, sha string, firstRec domain.ExternalCompletion, beforeRep store.RequestMetricsReport) {
	t.Helper()
	afterJSON, _ := env.callOwner(t, 0, "stats", "request", "--request", env.requestID, "--format", "json")
	var afterRep store.RequestMetricsReport
	if err := json.Unmarshal([]byte(afterJSON), &afterRep); err != nil {
		t.Fatal(err)
	}
	if afterRep.ExternalCompletion == nil || *afterRep.ExternalCompletion != firstRec {
		t.Fatalf("after stats external_completion=%+v want %+v", afterRep.ExternalCompletion, firstRec)
	}
	if afterRep.Flow.State != "in_progress" || afterRep.Flow.CompletedAt != nil ||
		afterRep.Live.Counts.BlockedAssignments != 1 ||
		afterRep.Autonomy.OwnerMessages != beforeRep.Autonomy.OwnerMessages ||
		afterRep.Autonomy.CompletedWithoutRecordedOwnerHelp != nil {
		t.Fatalf("after stats altered lifecycle/metrics: flow=%+v live=%+v autonomy=%+v", afterRep.Flow, afterRep.Live.Counts, afterRep.Autonomy)
	}

	afterText, _ := env.callOwner(t, 0, "stats", "request", "--request", env.requestID, "--format", "text")
	assertContainsAll(t, "after text", afterText,
		"state=in_progress",
		"blocked=1",
		"Blocked assignments:",
		"Claimed revision: "+sha,
		"Claimed assistance source: unknown",
		"Observed recorded_at: "+firstRec.Observed.RecordedAt,
		"Observed credential: owner (does not prove human participation)",
		"completed_without_recorded_owner_help=n/a",
	)

	badPayload := mutateStatsJSON(t, []byte(afterJSON), false, "not-a-sha", "external_completion", "claimed", "revision")
	if validStatsReport("request", badPayload) {
		t.Fatal("validStatsReport accepted malformed external_completion revision")
	}
	badCred := mutateStatsJSON(t, []byte(afterJSON), false, "human", "external_completion", "observed", "recorded_by_credential")
	if validStatsReport("request", badCred) {
		t.Fatal("validStatsReport accepted invalid external_completion credential")
	}
}

func TestExternalCompletionCLIAndStatsRequestJSONAndText(t *testing.T) {
	env := setupExternalCompletionCLIEnv(t)
	shaNotInRepo := strings.Repeat("f", 40)

	// Before recording: stats request JSON has external_completion: null, text shows Recorded: none and block.
	// Read-only stats keeps ignoring ARTEL_REQUEST_CREDENTIAL_FILE when owner --token-file is supplied.
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", env.coordGrantPath)
	beforeJSON, _ := env.callOwner(t, 0, "stats", "request", "--request", env.requestID)
	var beforeRep store.RequestMetricsReport
	if err := json.Unmarshal([]byte(beforeJSON), &beforeRep); err != nil {
		t.Fatal(err)
	}
	if beforeRep.ExternalCompletion != nil || beforeRep.Live.Counts.BlockedAssignments != 1 {
		t.Fatalf("unexpected pre-record stats: ext=%+v blocked=%d", beforeRep.ExternalCompletion, beforeRep.Live.Counts.BlockedAssignments)
	}
	beforeText, _ := env.callOwner(t, 0, "stats", "request", "--request", env.requestID, "--format", "text")
	assertContainsAll(t, "before text", beforeText, env.requestID, "state=in_progress", "blocked=1", "Blocked assignments:", "Recorded: none")

	// Participant env must be rejected fail-closed with exit 2 even when ARTEL_TOKEN_FILE, XDG, or --token-file is available.
	assertExternalCompletionRejectsParticipantEnv(t, env, shaNotInRepo)

	// Clear participant env for raw-participant-token HTTP 401 check and legitimate owner recording.
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	t.Setenv("ARTEL_TOKEN_FILE", "")
	var outBuf, errBuf bytes.Buffer
	if code := run([]string{
		"requests", "external-completion",
		"--endpoint", env.endpoint, "--token-file", env.rawCoordTokenPath,
		"--request", env.requestID, "--revision", shaNotInRepo,
	}, &outBuf, &errBuf); code != 1 || !strings.Contains(errBuf.String(), "HTTP 401") {
		t.Fatalf("participant token exit=%d stderr=%s", code, errBuf.String())
	}

	firstOut, _ := env.callOwner(t, 0, "requests", "external-completion", "--request", env.requestID, "--revision", shaNotInRepo)
	var firstRec domain.ExternalCompletion
	if err := json.Unmarshal([]byte(firstOut), &firstRec); err != nil {
		t.Fatal(err)
	}
	if firstRec.RequestID != env.requestID || firstRec.Claimed.Revision != shaNotInRepo ||
		firstRec.Claimed.AssistanceSource != domain.ExternalAssistanceUnknown ||
		firstRec.Observed.RecordedByCredential != domain.RequestOwner || firstRec.Observed.RecordedAt == "" {
		t.Fatalf("unexpected first record: %+v", firstRec)
	}

	repeatOut, _ := env.callOwner(t, 0, "requests", "external-completion",
		"--request", env.requestID, "--revision", shaNotInRepo, "--assistance-source", "unknown")
	var repeatRec domain.ExternalCompletion
	if err := json.Unmarshal([]byte(repeatOut), &repeatRec); err != nil {
		t.Fatal(err)
	}
	if repeatRec != firstRec {
		t.Fatalf("repeat altered record: got %+v want %+v", repeatRec, firstRec)
	}

	_, conflictErr := env.callOwner(t, 1, "requests", "external-completion",
		"--request", env.requestID, "--revision", shaNotInRepo, "--assistance-source", "initiator_agent")
	if !strings.Contains(conflictErr, "HTTP 409") {
		t.Fatalf("expected HTTP 409 on conflict, got: %s", conflictErr)
	}

	assertCLIStatsAfterExternalCompletion(t, env, shaNotInRepo, firstRec, beforeRep)
}

func TestCloseExternalCLIRejectsInvalidUTF8BeforePUT(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	dir := t.TempDir()
	priv := filepath.Join(dir, "private")
	if err := os.MkdirAll(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(priv, "owner.token")
	if err := os.WriteFile(tokenPath, []byte(strings.Repeat("2", 64)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("invalid reason reached HTTP: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	var out, errOut bytes.Buffer
	code := runRequestCloseExternal([]string{
		"--endpoint", srv.URL, "--token-file", tokenPath,
		"--request", uuid.NewV4().String(), "--revision", strings.Repeat("a", 40),
		"--block-event-id", uuid.NewV4().String(), "--reason", " invalid " + string([]byte{0xff}) + " ",
	}, &out, &errOut)
	if code != 2 || out.Len() != 0 {
		t.Fatalf("invalid reason: exit=%d stdout=%q stderr=%q", code, &out, &errOut)
	}
}

func TestExternalCompletionCLIReceiptMismatchRejected(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	base := t.TempDir()
	priv := filepath.Join(base, "private")
	if err := os.MkdirAll(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(priv, "owner.token")
	if err := os.WriteFile(tokenPath, []byte(strings.Repeat("2", 64)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	reqID := uuid.NewV4().String()
	shaWanted := strings.Repeat("a", 40)
	shaWrong := strings.Repeat("b", 40)
	recordedAt := time.Now().UTC().Format(time.RFC3339Nano)

	var serverReply domain.ExternalCompletion
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(serverReply)
	}))
	defer srv.Close()

	cases := []struct {
		name     string
		cliArgs  []string
		replyRev string
		replySrc domain.ExternalAssistanceSource
	}{
		{
			name:     "mismatched revision",
			cliArgs:  []string{"--revision", shaWanted},
			replyRev: shaWrong,
			replySrc: domain.ExternalAssistanceUnknown,
		},
		{
			name:     "mismatched default unknown assistance source",
			cliArgs:  []string{"--revision", shaWanted},
			replyRev: shaWanted,
			replySrc: domain.ExternalAssistanceHuman,
		},
		{
			name:     "mismatched explicit assistance source",
			cliArgs:  []string{"--revision", shaWanted, "--assistance-source", "initiator_agent"},
			replyRev: shaWanted,
			replySrc: domain.ExternalAssistanceUnknown,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			serverReply = domain.ExternalCompletion{
				RequestID: reqID,
				Claimed: domain.ExternalCompletionClaimed{
					Revision:         tc.replyRev,
					AssistanceSource: tc.replySrc,
				},
				Observed: domain.ExternalCompletionObserved{
					RecordedAt:           recordedAt,
					RecordedByCredential: domain.RequestOwner,
				},
			}
			key := uuid.NewV4().String()
			args := append([]string{
				"requests", "external-completion",
				"--endpoint", srv.URL,
				"--token-file", tokenPath,
				"--request", reqID,
				"--request-id", key,
			}, tc.cliArgs...)
			var outBuf, errBuf bytes.Buffer
			if code := run(args, &outBuf, &errBuf); code != 1 || outBuf.Len() != 0 || !strings.Contains(errBuf.String(), "invalid mutation receipt; retry with --request-id "+key) {
				t.Fatalf("got exit=%d out=%q err=%q, want exit 1 with retry key %s", code, outBuf.String(), errBuf.String(), key)
			}
		})
	}
}

func TestCloseExternalCLICancelFlowAndStderrHint(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	dir := t.TempDir()
	priv := filepath.Join(dir, "private")
	if err := os.MkdirAll(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(priv, "owner.token")
	if err := os.WriteFile(tokenPath, []byte(strings.Repeat("2", 64)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reqID := uuid.NewV4().String()
	unitID := uuid.NewV4().String()
	blockID := uuid.NewV4().String()
	sha := strings.Repeat("a", 40)
	closedAt := time.Now().UTC().Format(time.RFC3339Nano)

	var mu sync.Mutex
	var seenBody map[string]any
	var reply domain.ExternalRequestClosure
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		mu.Lock()
		seenBody = body
		resp := reply
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	baseArgs := []string{
		"--endpoint", srv.URL,
		"--token-file", tokenPath,
		"--request", reqID,
		"--revision", sha,
		"--block-event-id", blockID,
		"--reason", "closed outside artel",
	}

	setReply := func(next domain.ExternalRequestClosure) {
		mu.Lock()
		reply = next
		seenBody = nil
		mu.Unlock()
	}
	getSeenBody := func() map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return seenBody
	}

	setReply(domain.ExternalRequestClosure{
		RequestID: reqID, Reason: "closed outside artel", ClosedAt: closedAt, Revision: sha, BlockEventID: blockID,
		FlowUnitID: unitID, FlowOutcomeAtClose: "open",
	})
	assertCloseExternalDefaultCLI(t, baseArgs, getSeenBody, unitID, reqID)

	setReply(domain.ExternalRequestClosure{
		RequestID: reqID, Reason: "closed outside artel", ClosedAt: closedAt, Revision: sha, BlockEventID: blockID,
		FlowUnitID: unitID, FlowCancelled: true, FlowOutcomeAtClose: "cancelled",
	})
	assertCloseExternalCancelFlowCLI(t, baseArgs, getSeenBody)

	setReply(domain.ExternalRequestClosure{
		RequestID: reqID, Reason: "closed outside artel", ClosedAt: closedAt, Revision: sha, BlockEventID: blockID,
		FlowUnitID: unitID, FlowCancelled: false, FlowOutcomeAtClose: "open",
	})
	assertCloseExternalRejectsUnconfirmedCancelCLI(t, baseArgs)
}

func assertCloseExternalDefaultCLI(t *testing.T, baseArgs []string, getSeenBody func() map[string]any, unitID, reqID string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	if code := runRequestCloseExternal(baseArgs, &outBuf, &errBuf); code != 0 {
		t.Fatalf("got exit=%d out=%q err=%q", code, outBuf.String(), errBuf.String())
	}
	seen := getSeenBody()
	if _, hasCancel := seen["cancel_flow"]; hasCancel {
		t.Fatalf("default close must omit cancel_flow, got %+v", seen)
	}
	var got domain.ExternalRequestClosure
	if err := json.Unmarshal(outBuf.Bytes(), &got); err != nil {
		t.Fatalf("stdout must stay pure JSON: %v (%q)", err, outBuf.String())
	}
	if got.FlowUnitID != unitID || got.FlowOutcomeAtClose != "open" || got.FlowCancelled {
		t.Fatalf("unexpected stdout receipt: %+v", got)
	}
	hint := errBuf.String()
	if !strings.Contains(hint, "was open at closure") || !strings.Contains(hint, unitID) || !strings.Contains(hint, reqID) ||
		!strings.Contains(hint, "artelctl flow confirm --help") || !strings.Contains(hint, "artelctl flow cancel --help") {
		t.Fatalf("missing expected closure-time stderr hint: %q", hint)
	}
}

func assertCloseExternalCancelFlowCLI(t *testing.T, baseArgs []string, getSeenBody func() map[string]any) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	args := append(append([]string{}, baseArgs...), "--cancel-flow")
	if code := runRequestCloseExternal(args, &outBuf, &errBuf); code != 0 || errBuf.Len() != 0 {
		t.Fatalf("got exit=%d out=%q err=%q", code, outBuf.String(), errBuf.String())
	}
	seen := getSeenBody()
	if seen["cancel_flow"] != true {
		t.Fatalf("expected cancel_flow=true in request body, got %+v", seen)
	}
	var got domain.ExternalRequestClosure
	if err := json.Unmarshal(outBuf.Bytes(), &got); err != nil {
		t.Fatalf("stdout must stay pure JSON: %v (%q)", err, outBuf.String())
	}
	if !got.FlowCancelled || got.FlowOutcomeAtClose != "cancelled" {
		t.Fatalf("unexpected cancel-flow receipt: %+v", got)
	}
}

func assertCloseExternalRejectsUnconfirmedCancelCLI(t *testing.T, baseArgs []string) {
	t.Helper()
	key := uuid.NewV4().String()
	var outBuf, errBuf bytes.Buffer
	args := append(append([]string{}, baseArgs...), "--cancel-flow", "--request-id", key)
	if code := runRequestCloseExternal(args, &outBuf, &errBuf); code != 1 || outBuf.Len() != 0 || !strings.Contains(errBuf.String(), "invalid mutation receipt; retry with --request-id "+key) {
		t.Fatalf("expected receipt rejection: exit=%d out=%q err=%q", code, outBuf.String(), errBuf.String())
	}
}
