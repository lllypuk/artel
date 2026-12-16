package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

type externalCompletionCLIEnv struct {
	endpoint          string
	tokenPath         string
	coordGrantPath    string
	rawCoordTokenPath string
	requestID         string
}

func setupExternalCompletionCLIEnv(t *testing.T) externalCompletionCLIEnv {
	t.Helper()
	base := t.TempDir()
	priv := filepath.Join(base, "private")
	projRoot := filepath.Join(base, "non-git-root")
	for _, dir := range []string{priv, projRoot} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ownerToken := strings.Repeat("1", 64)
	tokenPath := filepath.Join(priv, "owner.token")
	if err := os.WriteFile(tokenPath, []byte(ownerToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := store.Open(t.Context(), filepath.Join(base, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	srv := httptest.NewServer(nil)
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
		endpoint:          srv.URL,
		tokenPath:         tokenPath,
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

	shaNotInRepo := strings.Repeat("f", 40)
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
