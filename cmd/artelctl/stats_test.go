package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func setupStatsCLIScenario(t *testing.T, h *cliResultHarness) (req domain.Request, card domain.RequestCard, coordGrantPath string) {
	t.Helper()
	initCLIGitRepo(t, h.project.RootPath)
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	created, _ := h.call(t, 0, "requests", "create", "--project", h.project.ID, "--protocol", domain.RequestProtocolReviewFlow, "--goal", "Stats CLI test")
	if err := json.Unmarshal([]byte(created), &req); err != nil {
		t.Fatal(err)
	}
	coordGrantPath = filepath.Join(h.home, "private", "coordinator.grant")
	h.call(t, 0, "requests", "credential", "--request", req.ID, "--participant", "coordinator", "--output", coordGrantPath)

	runCoord := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		full := append([]string{"requests"}, append(args, "--endpoint", h.endpoint, "--agent-file", coordGrantPath)...)
		if code := run(full, &stdout, &stderr); code != 0 {
			t.Fatalf("requests %v exit %d: %s", args, code, stderr.String())
		}
		return stdout.String()
	}
	runCoord("start")
	cardJSON := runCoord("add-card", "--title", "Stats target card")
	if err := json.Unmarshal([]byte(cardJSON), &card); err != nil {
		t.Fatal(err)
	}
	devGrantPath := filepath.Join(h.home, "private", "developer.grant")
	h.call(t, 0, "requests", "credential", "--request", req.ID, "--participant", card.ID, "--output", devGrantPath)
	var devOut, devErr bytes.Buffer
	if code := run([]string{"requests", "move", "--endpoint", h.endpoint, "--agent-file", devGrantPath, "--card", card.ID, "--state", "development", "--expected-version", "1"}, &devOut, &devErr); code != 0 {
		t.Fatalf("developer move failed: %d: %s", code, devErr.String())
	}
	return req, card, coordGrantPath
}

func assertStatsCLISubcommands(t *testing.T, h *cliResultHarness, req domain.Request, card domain.RequestCard) {
	t.Helper()
	fromTS := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	toTS := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)

	projOut, projErr := h.call(t, 0, "stats", "project", "--project", h.project.ID, "--json")
	if projErr != "" {
		t.Fatalf("unexpected stderr: %s", projErr)
	}
	var projRep store.ProjectMetricsReport
	if err := json.Unmarshal([]byte(projOut), &projRep); err != nil {
		t.Fatalf("invalid project stats JSON: %v: %s", err, projOut)
	}
	if projRep.ProjectID != h.project.ID || projRep.Live.Counts.OpenRequests.InProgress != 1 || projRep.Live.Counts.OpenCards.Total != 1 {
		t.Fatalf("unexpected project report: %+v", projRep)
	}

	reqOut, _ := h.call(t, 0, "stats", "request", "--request", req.ID, "--from", fromTS, "--to", toTS)
	var reqRep store.RequestMetricsReport
	if err := json.Unmarshal([]byte(reqOut), &reqRep); err != nil {
		t.Fatalf("invalid request stats JSON: %v: %s", err, reqOut)
	}
	if reqRep.RequestID != req.ID || reqRep.Flow.State != "in_progress" || len(reqRep.Cards) != 1 {
		t.Fatalf("unexpected request report: %+v", reqRep)
	}

	assertStatsCLIReviewsSubcommand(t, h, req)

	taskOut, _ := h.call(t, 0, "stats", "task", "--card", card.ID)
	var taskRep store.CardMetricsReport
	if err := json.Unmarshal([]byte(taskOut), &taskRep); err != nil {
		t.Fatalf("invalid task stats JSON: %v: %s", err, taskOut)
	}
	if taskRep.CardID != card.ID || taskRep.Flow.State != "development" {
		t.Fatalf("unexpected task report: %+v", taskRep)
	}
	h.call(t, 0, "stats", "task", "--card", card.ID, "--request", req.ID, "--from", fromTS)

	agentsOut, _ := h.call(t, 0, "stats", "agents",
		"--project", h.project.ID, "--request", req.ID, "--card", card.ID,
		"--role", "developer", "--adapter", "agy", "--profile", "unknown",
		"--model", "gemini-pro-orchestrator-neon", "--from", fromTS, "--to", toTS, "--json",
	)
	var agentsRep store.AgentMetricsReport
	if err := json.Unmarshal([]byte(agentsOut), &agentsRep); err != nil {
		t.Fatalf("invalid agents stats JSON: %v: %s", err, agentsOut)
	}
	if agentsRep.Window.AsOf == "" || agentsRep.Groups == nil {
		t.Fatalf("unexpected agents report: %+v", agentsRep)
	}

	claudeOut, _ := h.call(t, 0, "stats", "agents",
		"--project", h.project.ID, "--adapter", "claude", "--json",
	)
	var claudeRep store.AgentMetricsReport
	if err := json.Unmarshal([]byte(claudeOut), &claudeRep); err != nil {
		t.Fatalf("invalid claude agents stats JSON: %v: %s", err, claudeOut)
	}
	if claudeRep.Window.AsOf == "" || claudeRep.Groups == nil {
		t.Fatalf("unexpected claude agents report: %+v", claudeRep)
	}
}

func assertStatsCLIReviewsSubcommand(t *testing.T, h *cliResultHarness, req domain.Request) {
	t.Helper()
	revOut, revErr := h.call(t, 0, "stats", "reviews", "--request", req.ID, "--json")
	if revErr != "" {
		t.Fatalf("unexpected stderr for stats reviews: %s", revErr)
	}
	var revRep store.RequestReviewsMetricsReport
	if err := json.Unmarshal([]byte(revOut), &revRep); err != nil {
		t.Fatalf("invalid reviews stats JSON: %v: %s", err, revOut)
	}
	if revRep.RequestID != req.ID || revRep.RequestState != "in_progress" || len(revRep.Rounds) != 0 || len(revRep.ACP.Intervals) != 1 {
		t.Fatalf("unexpected reviews report: %+v", revRep)
	}
}

func assertStatsCLIAuthDenied(t *testing.T, h *cliResultHarness, coordGrantPath string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	missingToken := filepath.Join(h.home, "private", "missing.token")
	if code := run([]string{"stats", "agents", "--endpoint", h.endpoint, "--token-file", missingToken}, &outBuf, &errBuf); code != 1 {
		t.Fatalf("missing token exit=%d want 1 stderr=%s", code, errBuf.String())
	}

	outBuf.Reset()
	errBuf.Reset()
	if code := run([]string{"stats", "agents", "--endpoint", h.endpoint, "--token-file", coordGrantPath}, &outBuf, &errBuf); code != 1 {
		t.Fatalf("grant JSON as token-file exit=%d want 1 stderr=%s", code, errBuf.String())
	}

	grantData, err := local.ReadPrivateFile(coordGrantPath)
	if err != nil {
		t.Fatal(err)
	}
	var grant app.RequestCredential
	if err := json.Unmarshal(grantData, &grant); err != nil {
		t.Fatal(err)
	}
	rawCoordTokenPath := filepath.Join(h.home, "private", "coord.token")
	if err := os.WriteFile(rawCoordTokenPath, []byte(grant.Token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outBuf.Reset()
	errBuf.Reset()
	if code := run([]string{"stats", "agents", "--endpoint", h.endpoint, "--token-file", rawCoordTokenPath}, &outBuf, &errBuf); code != 1 || !strings.Contains(errBuf.String(), "HTTP 401") {
		t.Fatalf("assignment token exit=%d stderr=%s", code, errBuf.String())
	}
	outBuf.Reset()
	errBuf.Reset()
	if code := run([]string{"stats", "reviews", "--request", uuid.NewV4().String(), "--endpoint", h.endpoint, "--token-file", rawCoordTokenPath}, &outBuf, &errBuf); code != 1 || !strings.Contains(errBuf.String(), "HTTP 401") {
		t.Fatalf("assignment token reviews exit=%d stderr=%s", code, errBuf.String())
	}
}

func TestStatsCLISubcommandsAndAuthBoundaries(t *testing.T) {
	h := newCLIResultHarness(t)
	req, card, coordGrantPath := setupStatsCLIScenario(t, h)
	// Ensure ARTEL_REQUEST_CREDENTIAL_FILE is ignored by stats (must still use owner --token-file).
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", coordGrantPath)
	assertStatsCLISubcommands(t, h, req, card)
	assertStatsCLIAuthDenied(t, h, coordGrantPath)
}

func TestStatsCLIHelpAndSyntaxValidation(t *testing.T) {
	for _, helpArgs := range [][]string{
		{"stats", "--help"},
		{"stats", "-h"},
		{"stats", "project", "--help"},
		{"stats", "request", "--help"},
		{"stats", "reviews", "--help"},
		{"stats", "task", "--help"},
		{"stats", "agents", "--help"},
	} {
		var out, errOut bytes.Buffer
		if code := run(helpArgs, &out, &errOut); code != 0 || errOut.Len() != 0 {
			t.Fatalf("%v: exit=%d err=%s", helpArgs, code, errOut.String())
		}
		if len(helpArgs) >= 2 && (helpArgs[1] == "--help" || helpArgs[1] == "agents") {
			if !strings.Contains(out.String(), "--card") || !strings.Contains(out.String(), "--profile") {
				t.Fatalf("%v help missing --card/--profile notes:\n%s", helpArgs, out.String())
			}
		} else if len(helpArgs) >= 2 && helpArgs[1] == "task" {
			if !strings.Contains(out.String(), "--card") {
				t.Fatalf("%v help missing --card note:\n%s", helpArgs, out.String())
			}
		}
	}

	badID := "not-a-uuid"
	validID := uuid.NewV4().String()
	t1 := "2026-12-12T10:00:00Z"
	t0 := "2026-12-12T09:00:00Z"
	for _, badArgs := range [][]string{
		{"stats"},
		{"stats", "unknown"},
		{"stats", "project"},
		{"stats", "project", "--project", badID},
		{"stats", "project", "--project", validID, "--as-of", t1},
		{"stats", "project", "--project", validID, "--agent-file", "/tmp/x"},
		{"stats", "request"},
		{"stats", "request", "--request", badID},
		{"stats", "reviews"},
		{"stats", "reviews", "--request", badID},
		{"stats", "reviews", "--request", validID, "--from", t0},
		{"stats", "reviews", "--request", validID, "--to", t1},
		{"stats", "reviews", "--request", validID, "--as-of", t1},
		{"stats", "reviews", "--request", validID, "--agent-file", "/tmp/x"},
		{"stats", "task"},
		{"stats", "task", "--task", validID},
		{"stats", "task", "--card", badID},
		{"stats", "task", "--card", validID, "--request", badID},
		{"stats", "agents", "--role", "owner"},
		{"stats", "agents", "--adapter", "unsupported"},
		{"stats", "agents", "--profile", ""},
		{"stats", "agents", "--model", ""},
		{"stats", "agents", "--from", ""},
		{"stats", "agents", "--from", "not-rfc3339"},
		{"stats", "agents", "--from", t1, "--to", t0},
		{"stats", "agents", "--from", t1, "--to", t1},
		{"stats", "agents", "--endpoint", "http://example.invalid:7331"},
		{"stats", "agents", "extra-arg"},
	} {
		var out, errOut bytes.Buffer
		if code := run(badArgs, &out, &errOut); code != 2 || out.Len() != 0 || errOut.Len() == 0 {
			t.Fatalf("%v: exit=%d out=%q err=%q", badArgs, code, out.String(), errOut.String())
		}
	}
}

type statsValidationBaselines struct {
	projectID       string
	requestID       string
	cardID          string
	projectJSON     []byte
	requestJSON     []byte
	reviewsJSON     []byte
	taskJSON        []byte
	agentsEmptyJSON []byte
	agentsGroupJSON []byte
}

func mustStatsJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func seedStatsProject(t *testing.T, s *store.Store) domain.Project {
	t.Helper()
	p := domain.Project{ID: uuid.NewV4().String(), RootPath: "/stats/" + uuid.NewV4().String(), Name: "test", Version: 1, QueueVersion: 1}
	_, err := s.Apply(t.Context(), store.Mutation{Key: uuid.NewV4().String()}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		snap.Projects = append(snap.Projects, p)
		return store.Result{Status: 201, Body: []byte(`{}`)}, &store.Event{Action: "seed", ProjectID: p.ID, Timestamp: "2026-11-19T00:00:00Z"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func seedStatsValidationBaselines(t *testing.T) statsValidationBaselines {
	t.Helper()
	s, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	proj := seedStatsProject(t, s)
	createRes, err := s.MutateRequest(t.Context(), store.RequestTarget{
		Action: "create", Actor: domain.RequestOwner,
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "Stats response validation", ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(createRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := s.MutateRequest(t.Context(), store.RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		Title: "Validation card",
	})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}

	coordModel := "gpt-6.2-astra"
	coordProf := "coord-prof-val-01"
	codex := "codex"
	codexVer := "2.13.0"
	stopReason := "end_turn"
	inTok := int64(42)
	outTok := int64(8)
	claim, err := s.ClaimACPWithProfile(t.Context(), proj.ID, func(string, string) store.ACPTurnProfile {
		return store.ACPTurnProfile{Key: coordProf, Model: &coordModel}
	})
	if err != nil || claim == nil {
		t.Fatalf("claim ACP: %+v %v", claim, err)
	}
	if err := s.StartACPPromptWithMeta(t.Context(), claim, "sess-val-1", coordProf, store.ACPTurnStart{
		Adapter: &codex, AdapterVersion: &codexVer,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACPWithObservation(t.Context(), claim, "", store.ACPTurnFinish{
		Adapter: &codex, AdapterVersion: &codexVer, PromptFinished: true, StopReason: &stopReason,
		Usage: store.ACPTurnUsage{InputTokens: &inTok, OutputTokens: &outTok},
	}); err != nil {
		t.Fatal(err)
	}

	baseTS := time.Now().UTC().Add(-time.Hour)
	fromFrac := time.Date(baseTS.Year(), baseTS.Month(), baseTS.Day(), baseTS.Hour(), baseTS.Minute(), baseTS.Second(), 123456000, time.UTC)
	toFrac := fromFrac.Add(2*time.Hour + 654321000*time.Nanosecond)
	fracPeriod := store.MetricsPeriod{From: &fromFrac, To: &toFrac}

	projRep, err := s.ProjectMetrics(t.Context(), store.ProjectMetricsQuery{ProjectID: proj.ID})
	if err != nil {
		t.Fatal(err)
	}
	reqRep, err := s.RequestMetrics(t.Context(), store.RequestMetricsQuery{RequestID: req.ID, Period: fracPeriod})
	if err != nil {
		t.Fatal(err)
	}
	reviewsRep, err := s.RequestReviewsMetrics(t.Context(), store.RequestReviewsMetricsQuery{RequestID: req.ID})
	if err != nil {
		t.Fatal(err)
	}
	cardRep, err := s.CardMetrics(t.Context(), store.CardMetricsQuery{CardID: card.ID})
	if err != nil {
		t.Fatal(err)
	}
	agentsEmptyRep, err := s.AgentMetrics(t.Context(), store.AgentMetricsQuery{ProjectID: proj.ID, ProfileKey: "unused-profile"})
	if err != nil {
		t.Fatal(err)
	}
	agentsGroupRep, err := s.AgentMetrics(t.Context(), store.AgentMetricsQuery{ProjectID: proj.ID, Period: fracPeriod})
	if err != nil {
		t.Fatal(err)
	}
	if len(agentsEmptyRep.Groups) != 0 || len(agentsGroupRep.Groups) != 1 {
		t.Fatalf("unexpected group counts: empty=%d populated=%d", len(agentsEmptyRep.Groups), len(agentsGroupRep.Groups))
	}
	return statsValidationBaselines{
		projectID:       proj.ID,
		requestID:       req.ID,
		cardID:          card.ID,
		projectJSON:     mustStatsJSON(t, projRep),
		requestJSON:     mustStatsJSON(t, reqRep),
		reviewsJSON:     mustStatsJSON(t, reviewsRep),
		taskJSON:        mustStatsJSON(t, cardRep),
		agentsEmptyJSON: mustStatsJSON(t, agentsEmptyRep),
		agentsGroupJSON: mustStatsJSON(t, agentsGroupRep),
	}
}

func stepStatsJSON(t *testing.T, cur any, seg string) any {
	t.Helper()
	if obj, ok := cur.(map[string]any); ok {
		next, exists := obj[seg]
		if !exists {
			t.Fatalf("missing path key %q", seg)
		}
		return next
	}
	if arr, ok := cur.([]any); ok {
		idx, err := strconv.Atoi(seg)
		if err != nil || idx < 0 || idx >= len(arr) {
			t.Fatalf("invalid array index %q (len %d)", seg, len(arr))
		}
		return arr[idx]
	}
	t.Fatalf("cannot traverse %T at %q", cur, seg)
	return nil
}

func mutateStatsJSON(t *testing.T, base []byte, remove bool, val any, path ...string) []byte {
	t.Helper()
	var doc any
	if err := json.Unmarshal(base, &doc); err != nil {
		t.Fatal(err)
	}
	if len(path) == 0 {
		t.Fatal("empty mutation path")
	}
	cur := doc
	for _, seg := range path[:len(path)-1] {
		cur = stepStatsJSON(t, cur, seg)
	}
	last := path[len(path)-1]
	obj, ok := cur.(map[string]any)
	if !ok {
		t.Fatalf("expected object before %q in %v", last, path)
	}
	if remove {
		delete(obj, last)
	} else {
		obj[last] = val
	}
	return mustStatsJSON(t, doc)
}

func replaceStatsMapKey(t *testing.T, base []byte, oldKey, newKey string, val any, path ...string) []byte {
	t.Helper()
	oldPath := append(append([]string(nil), path...), oldKey)
	newPath := append(append([]string(nil), path...), newKey)
	removed := mutateStatsJSON(t, base, true, nil, oldPath...)
	return mutateStatsJSON(t, removed, false, val, newPath...)
}

func statsResponseServer(t *testing.T, token string) (*httptest.Server, *[]byte) {
	t.Helper()
	var payload []byte
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)
	return srv, &payload
}

func assertStatsCLIPayload(t *testing.T, endpoint, tokenPath string, args []string, target *[]byte, body []byte, wantCode int) {
	t.Helper()
	*target = body
	var out, errOut bytes.Buffer
	full := append([]string(nil), args...)
	full = append(full, "--endpoint", endpoint, "--token-file", tokenPath)
	code := run(full, &out, &errOut)
	if code != wantCode {
		t.Fatalf("%v exit=%d want %d out=%q err=%q", args, code, wantCode, out.String(), errOut.String())
	}
	if wantCode == 0 {
		if errOut.Len() != 0 || !json.Valid(out.Bytes()) {
			t.Fatalf("%v unexpected output out=%q err=%q", args, out.String(), errOut.String())
		}
		return
	}
	if out.Len() != 0 || !strings.Contains(errOut.String(), "artelctl stats: invalid API response") {
		t.Fatalf("%v expected invalid API response diagnostic, got out=%q err=%q", args, out.String(), errOut.String())
	}
}

func TestStatsCLIResponseValidation(t *testing.T) {
	b := seedStatsValidationBaselines(t)
	tokenPath := filepath.Join(t.TempDir(), "private", "owner.token")
	token, err := local.InitToken(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	srv, payload := statsResponseServer(t, token)

	projArgs := []string{"stats", "project", "--project", b.projectID}
	reqArgs := []string{"stats", "request", "--request", b.requestID}
	revArgs := []string{"stats", "reviews", "--request", b.requestID}
	taskArgs := []string{"stats", "task", "--card", b.cardID}
	agentsArgs := []string{"stats", "agents"}
	zeroStageTime := map[string]any{"total_ms": 0, "known_cards": 0, "unknown_cards": 0}
	dynamicFailures := map[string]any{"timeout": 2, "custom_failure": 1}

	for _, tc := range []struct {
		name string
		args []string
		body []byte
	}{
		{"project baseline", projArgs, b.projectJSON},
		{"request fractional window baseline", reqArgs, b.requestJSON},
		{"reviews baseline", revArgs, b.reviewsJSON},
		{"task zero-blocked baseline", taskArgs, b.taskJSON},
		{"agents empty-groups zero/null baseline", agentsArgs, b.agentsEmptyJSON},
		{"agents populated-group fractional baseline", agentsArgs, b.agentsGroupJSON},
		{"project populated by_failure_kind", projArgs, mutateStatsJSON(t, b.projectJSON, false, dynamicFailures, "reliability", "by_failure_kind")},
		{"agents populated totals and group by_failure_kind", agentsArgs, mutateStatsJSON(t,
			mutateStatsJSON(t, b.agentsGroupJSON, false, dynamicFailures, "totals", "reliability", "by_failure_kind"),
			false, dynamicFailures, "groups", "0", "reliability", "by_failure_kind",
		)},
	} {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			assertStatsCLIPayload(t, srv.URL, tokenPath, tc.args, payload, tc.body, 0)
		})
	}

	for _, tc := range []struct {
		name string
		args []string
		body []byte
	}{
		// Invalid observation timestamps with required structure intact.
		{"agents invalid as_of", agentsArgs, mutateStatsJSON(t, b.agentsEmptyJSON, false, "invalid", "window", "as_of")},
		{"agents invalid from", agentsArgs, mutateStatsJSON(t, b.agentsGroupJSON, false, "not-a-timestamp", "window", "from")},
		{"agents empty to", agentsArgs, mutateStatsJSON(t, b.agentsGroupJSON, false, "", "window", "to")},
		{"project non-rfc3339 as_of", projArgs, mutateStatsJSON(t, b.projectJSON, false, "2026-12-12", "window", "as_of")},
		{"request invalid as_of", reqArgs, mutateStatsJSON(t, b.requestJSON, false, "invalid", "window", "as_of")},
		{"reviews invalid as_of", revArgs, mutateStatsJSON(t, b.reviewsJSON, false, "invalid", "window", "as_of")},
		{"reviews invalid request_state", revArgs, mutateStatsJSON(t, b.reviewsJSON, false, "unknown_state", "request_state")},
		{"reviews null rounds", revArgs, mutateStatsJSON(t, b.reviewsJSON, false, nil, "rounds")},
		{"reviews missing revmux.by_state key", revArgs, mutateStatsJSON(t, b.reviewsJSON, true, nil, "revmux", "by_state", "degraded")},
		{"reviews missing revmux.by_telemetry_status key", revArgs, mutateStatsJSON(t, b.reviewsJSON, true, nil, "revmux", "by_telemetry_status", "partial")},
		{"reviews invalid interval kind", revArgs, mutateStatsJSON(t, b.reviewsJSON, false, "rework_only", "acp", "intervals", "0", "kind")},
		{"reviews unknown field", revArgs, mutateStatsJSON(t, b.reviewsJSON, false, 1, "extra")},
		{"task invalid as_of", taskArgs, mutateStatsJSON(t, b.taskJSON, false, "invalid", "window", "as_of")},

		// Omitted required metrics and non-nullable nulls with valid timestamps intact.
		{"adversarial-8 reproducer", agentsArgs, []byte(`{"window":{"as_of":"invalid"},"groups":[]}`)},
		{"agents valid as_of missing totals", agentsArgs, []byte(`{"window":{"as_of":"2026-12-12T10:00:00Z"},"groups":[]}`)},
		{"agents missing totals", agentsArgs, mutateStatsJSON(t, b.agentsEmptyJSON, true, nil, "totals")},
		{"agents null totals", agentsArgs, mutateStatsJSON(t, b.agentsEmptyJSON, false, nil, "totals")},
		{"agents missing window.from", agentsArgs, mutateStatsJSON(t, b.agentsEmptyJSON, true, nil, "window", "from")},
		{"agents missing totals.usage.cost", agentsArgs, mutateStatsJSON(t, b.agentsEmptyJSON, true, nil, "totals", "usage", "cost")},
		{"agents null by_currency", agentsArgs, mutateStatsJSON(t, b.agentsEmptyJSON, false, nil, "totals", "usage", "cost", "by_currency")},
		{"agents null groups", agentsArgs, mutateStatsJSON(t, b.agentsEmptyJSON, false, nil, "groups")},
		{"agents group item missing usage", agentsArgs, mutateStatsJSON(t, b.agentsGroupJSON, true, nil, "groups", "0", "usage")},
		{"agents group item missing nullable profile_key", agentsArgs, mutateStatsJSON(t, b.agentsGroupJSON, true, nil, "groups", "0", "key", "profile_key")},
		{"project missing flow", projArgs, mutateStatsJSON(t, b.projectJSON, true, nil, "flow")},
		{"project missing archived", projArgs, mutateStatsJSON(t, b.projectJSON, true, nil, "archived")},
		{"project null live", projArgs, mutateStatsJSON(t, b.projectJSON, false, nil, "live")},
		{"project missing live.running", projArgs, mutateStatsJSON(t, b.projectJSON, true, nil, "live", "running")},
		{"request missing waits", reqArgs, mutateStatsJSON(t, b.requestJSON, true, nil, "waits")},
		{"request null cards", reqArgs, mutateStatsJSON(t, b.requestJSON, false, nil, "cards")},
		{"task missing developer_effort", taskArgs, mutateStatsJSON(t, b.taskJSON, true, nil, "developer_effort")},
		{"task null developer_blocked_ms", taskArgs, mutateStatsJSON(t, b.taskJSON, false, nil, "developer_blocked_ms")},

		// Fixed six-stage schema keys for CardStageTimeMap and CardStageCounts, plus by_failure_kind null checks.
		{"project empty flow.card_stage_time", projArgs, mutateStatsJSON(t, b.projectJSON, false, map[string]any{}, "flow", "card_stage_time")},
		{"project missing flow.card_stage_time stage", projArgs, mutateStatsJSON(t, b.projectJSON, true, nil, "flow", "card_stage_time", "release")},
		{"project extra flow.card_stage_time stage", projArgs, mutateStatsJSON(t, b.projectJSON, false, zeroStageTime, "flow", "card_stage_time", "done")},
		{"project substituted flow.card_stage_time stage", projArgs, replaceStatsMapKey(t, b.projectJSON, "release", "done", zeroStageTime, "flow", "card_stage_time")},
		{"project malformed flow.card_stage_time metric", projArgs, mutateStatsJSON(t, b.projectJSON, true, nil, "flow", "card_stage_time", "planned", "known_cards")},
		{"project empty live open_cards.by_stage", projArgs, mutateStatsJSON(t, b.projectJSON, false, map[string]any{}, "live", "counts", "open_cards", "by_stage")},
		{"project substituted flow.cards_backlog.by_stage", projArgs, replaceStatsMapKey(t, b.projectJSON, "release", "done", 0, "flow", "cards_backlog", "by_stage")},
		{"request missing flow.card_stage_time stage", reqArgs, mutateStatsJSON(t, b.requestJSON, true, nil, "flow", "card_stage_time", "pull_request")},
		{"request empty flow.cards_backlog.by_stage", reqArgs, mutateStatsJSON(t, b.requestJSON, false, map[string]any{}, "flow", "cards_backlog", "by_stage")},
		{"request extra live open_cards.by_stage", reqArgs, mutateStatsJSON(t, b.requestJSON, false, 0, "live", "counts", "open_cards", "by_stage", "done")},
		{"request empty nested cards.stage_time", reqArgs, mutateStatsJSON(t, b.requestJSON, false, map[string]any{}, "cards", "0", "stage_time")},
		{"request substituted nested cards.stage_time", reqArgs, replaceStatsMapKey(t, b.requestJSON, "testing", "done", zeroStageTime, "cards", "0", "stage_time")},
		{"task empty flow.stage_time", taskArgs, mutateStatsJSON(t, b.taskJSON, false, map[string]any{}, "flow", "stage_time")},
		{"task extra flow.stage_time stage", taskArgs, mutateStatsJSON(t, b.taskJSON, false, zeroStageTime, "flow", "stage_time", "done")},
		{"task missing live open_cards.by_stage", taskArgs, mutateStatsJSON(t, b.taskJSON, true, nil, "live", "counts", "open_cards", "by_stage", "planned")},
		{"task null live open_cards.by_stage value", taskArgs, mutateStatsJSON(t, b.taskJSON, false, nil, "live", "counts", "open_cards", "by_stage", "planned")},
		{"agents null by_failure_kind", agentsArgs, mutateStatsJSON(t, b.agentsEmptyJSON, false, nil, "totals", "reliability", "by_failure_kind")},
		{"agents null by_failure_kind value", agentsArgs, mutateStatsJSON(t, b.agentsEmptyJSON, false, map[string]any{"timeout": nil}, "totals", "reliability", "by_failure_kind")},

		// Preserved strict decoding and canonical ID checks.
		{"agents top-level null", agentsArgs, []byte(`null`)},
		{"agents unknown field", agentsArgs, mutateStatsJSON(t, b.agentsEmptyJSON, false, 1, "extra")},
		{"agents trailing json", agentsArgs, append(append([]byte(nil), b.agentsEmptyJSON...), `{}`...)},
		{"project invalid uuid", projArgs, mutateStatsJSON(t, b.projectJSON, false, "not-a-uuid", "project_id")},
	} {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			assertStatsCLIPayload(t, srv.URL, tokenPath, tc.args, payload, tc.body, 1)
		})
	}
}

func TestStatsCLITaskResultReviewFlowAndWaitSeparation(t *testing.T) {
	rep := store.RequestMetricsReport{
		ProjectID: uuid.NewV4().String(),
		RequestID: uuid.NewV4().String(),
		Window:    store.MetricsWindow{AsOf: "2027-01-02T10:00:00Z"},
		Flow:      store.RequestFlow{State: "in_progress", CreatedAt: "2027-01-02T09:00:00Z"},
		Waits: store.WaitMetric{
			OwnerDecisionWaitMS: 1000,
			BlockedMS:           0,
			EventBlockedMS:      60000,
			TotalBlockedMS:      60000,
			CombinedHumanWaitMS: 1000,
		},
	}
	text := formatRequestStatsText(rep)
	want := "Waits: owner_decision_ms=1000 acp_blocked_ms=0 event_blocked_ms=60000 total_blocked_ms=60000 combined_human_wait_ms=1000"
	if !strings.Contains(text, want) {
		t.Fatalf("expected explicit ACP vs event block separation in stats request text, got:\n%s", text)
	}

	cid, rid, stopID := uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String()
	validRound := store.RequestReviewRoundMetrics{
		ReviewID: rid, CardID: cid, ResultVersion: 2, Round: 1, Cycle: 1,
		State: domain.RequestReviewPassed, CreatedAt: "2027-01-02T10:00:00Z",
		Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryUnknown, Source: domain.RequestReviewTelemetrySourceNone},
	}
	if !validReviewStatsRound(validRound) {
		t.Fatal("expected valid card_review round to pass validation")
	}
	badRound := validRound
	badRound.CardID = "not-a-uuid"
	if validReviewStatsRound(badRound) {
		t.Fatal("expected invalid card_id on round to be rejected")
	}

	validIV := store.RequestReviewACPInterval{
		Kind:      store.ReviewIntervalDuringReview,
		Window:    store.MetricsWindow{AsOf: "2027-01-02T10:00:00Z"},
		ReviewIDs: []string{rid},
	}
	if !validReviewStatsInterval(validIV) {
		t.Fatal("expected valid interval with review_ids to pass validation")
	}
	badIV := validIV
	badIV.ReviewIDs = []string{rid, "bad-uuid"}
	if validReviewStatsInterval(badIV) {
		t.Fatal("expected invalid UUID inside review_ids to be rejected")
	}

	validFlow := store.ProjectFlowMetricsReport{
		ProjectID: uuid.NewV4().String(), SnapshotID: "snap-1",
		Window: store.FlowMetricsWindow{
			AsOf: "2027-01-02T10:00:00Z", From: "2027-01-01T00:00:00Z", To: "2027-01-02T10:00:00Z",
			Timezone: "UTC", Bucket: store.FlowBucketDay,
		},
		Series: []store.FlowSeriesBucket{},
		Unit: &store.FlowUnitHistory{
			Item: store.FlowUnitListItem{
				ReviewCandidates: []store.FlowReviewCandidate{{
					CardID: cid, ReviewID: rid, ResultVersion: 2,
					PauseMode: domain.ReviewPauseModeLocalRework, RepeatStopID: stopID,
					ReadyAt: "2027-01-02T09:59:00Z",
				}},
			},
		},
	}
	if !validFlowStatsReport(mustStatsJSON(t, validFlow)) {
		t.Fatal("expected valid flow report with review_candidates to pass validation")
	}
	validFlow.Unit.Item.ReviewCandidates[0].PauseMode = "bogus_mode"
	if validFlowStatsReport(mustStatsJSON(t, validFlow)) {
		t.Fatal("expected invalid pause_mode in flow review_candidates to be rejected")
	}
}
