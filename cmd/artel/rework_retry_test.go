package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

func TestArtelReworkStrictDoneOnlyAndZeroPostOnOpenOrBlocked(t *testing.T) {
	tokFile, _ := writePrivateOwnerToken(t)
	origDiscover := discoverArtelDaemon
	t.Cleanup(func() { discoverArtelDaemon = origDiscover })

	projID := uuid.NewV4().String()
	doneReqID := uuid.NewV4().String()
	openReqID := uuid.NewV4().String()
	extReqID := uuid.NewV4().String()
	rev := strings.Repeat("a", 40)

	var postCalls atomic.Int32
	var lastGoal string
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postCalls.Add(1)
		}
		switch r.URL.Path {
		case "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/v1/projects":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []app.ProjectSummary{}})
		case "/v1/requests/by-number/10":
			_ = json.NewEncoder(w).Encode(domain.RequestNumberLookup{ShortID: 10, RequestID: openReqID, ProjectID: projID, State: "in_progress"})
		case "/v1/requests/by-number/11":
			_ = json.NewEncoder(w).Encode(domain.RequestNumberLookup{ShortID: 11, RequestID: extReqID, ProjectID: projID, State: domain.RequestClosedExternal})
		case "/v1/requests/by-number/12":
			_ = json.NewEncoder(w).Encode(domain.RequestNumberLookup{ShortID: 12, RequestID: doneReqID, ProjectID: projID, State: "done"})
		case "/v1/requests/by-number/13":
			// Simulates open->done race: lookup sees in_progress while show sees done!
			_ = json.NewEncoder(w).Encode(domain.RequestNumberLookup{ShortID: 13, RequestID: doneReqID, ProjectID: projID, State: "in_progress"})
		case "/acp/v1/requests/" + openReqID:
			_ = json.NewEncoder(w).Encode(domain.Request{ID: openReqID, ShortID: 10, ProjectID: projID, State: "in_progress"})
		case "/acp/v1/requests/" + extReqID:
			_ = json.NewEncoder(w).Encode(domain.Request{ID: extReqID, ShortID: 11, ProjectID: projID, State: domain.RequestClosedExternal})
		case "/acp/v1/requests/" + doneReqID:
			_ = json.NewEncoder(w).Encode(domain.Request{
				ID: doneReqID, ShortID: 12, ProjectID: projID, State: "done",
				Result: &domain.RequestResult{Revision: rev},
			})
		case "/acp/v1/requests/" + doneReqID + "/follow-up":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			lastGoal = body["goal"]
			_ = json.NewEncoder(w).Encode(domain.FollowUpCreateResult{
				Request: domain.Request{ID: uuid.NewV4().String(), ShortID: 13, ProjectID: projID, State: "todo"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) {
		return localtest.Daemon(t, srv.URL), nil
	}

	assertReworkOutcomes(t, tokFile, &postCalls, &lastGoal)
}

func assertReworkOutcomes(t *testing.T, tokFile string, postCalls *atomic.Int32, lastGoal *string) {
	t.Helper()
	var out, errOut bytes.Buffer
	rc := reworkCmd([]string{"--token-file", tokFile, "10", "Поправь ещё тест"}, &out, &errOut)
	if rc != 1 || postCalls.Load() != 0 || !strings.Contains(errOut.String(), "requests message") || !strings.Contains(errOut.String(), "не является нейтральной заметкой") {
		t.Fatalf("open task rework must send 0 POSTs and print wake warning: rc=%d posts=%d err=%q", rc, postCalls.Load(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	rc = reworkCmd([]string{"--token-file", tokFile, "11", "Доработай"}, &out, &errOut)
	if rc != 1 || postCalls.Load() != 0 {
		t.Fatalf("closed_external rework must send 0 POSTs: rc=%d posts=%d err=%q", rc, postCalls.Load(), errOut.String())
	}
	// Open->done race between by-number (in_progress) and show (done) MUST still send 0 POSTs!
	out.Reset()
	errOut.Reset()
	rc = reworkCmd([]string{"13", "Не отправлять при гонке", "--token-file", tokFile}, &out, &errOut)
	if rc != 1 || postCalls.Load() != 0 || !strings.Contains(errOut.String(), "artel retry 13") {
		t.Fatalf("open->done race rework must send 0 POSTs and emit bare decimal retry hint: rc=%d posts=%d err=%q", rc, postCalls.Load(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	rc = reworkCmd([]string{"#12", "Добавь проверку", "--token-file", tokFile}, &out, &errOut)
	if rc != 0 || postCalls.Load() != 1 || *lastGoal != "Добавь проверку" || !strings.Contains(out.String(), "#13") {
		t.Fatalf("done rework positional-first failed: rc=%d posts=%d goal=%q out=%q err=%q", rc, postCalls.Load(), *lastGoal, out.String(), errOut.String())
	}
}

func TestArtelRetryMultiCardGuardBlockEventIDAndNoAutoRetryOn409(t *testing.T) {
	tokFile, _ := writePrivateOwnerToken(t)
	origDiscover := discoverArtelDaemon
	t.Cleanup(func() { discoverArtelDaemon = origDiscover })

	projID := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	card1 := uuid.NewV4().String()
	card2 := uuid.NewV4().String()
	evA := uuid.NewV4().String()
	evB := uuid.NewV4().String()

	var switchCalls atomic.Int32
	committedKeys := map[string]domain.SwitchExecutorInput{}
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/v1/projects":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []app.ProjectSummary{}})
		case "/v1/acp/profiles":
			_ = json.NewEncoder(w).Encode(app.ACPProfileCatalogResponse{
				ACPConfigLoaded: true,
				Profiles:        []acp.SafeRoleProfileSummary{{Name: "dev-alt", Version: strings.Repeat("b", 64)}},
			})
		case "/v1/overview":
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf:           "2026-12-29T12:00:00Z",
				Projects:       []store.OverviewProject{},
				OpenRequests:   []store.OverviewOpenRequest{},
				QueuedRequests: []store.OverviewOpenRequest{},
				DoneRequests:   []store.OverviewDoneRequest{},
				OpenQuestions:  []store.OverviewQuestion{},
				Blockers: []store.OverviewBlocker{{
					ProjectID: projID, RequestID: reqID, Participant: card1, BlockSource: domain.RequestBlockSourceACP,
				}},
			})
		case "/acp/v1/events":
			_ = json.NewEncoder(w).Encode(store.RequestEventPage{
				Events: []domain.RequestEvent{{
					Seq: 1, EventID: evB, RequestID: reqID, ProjectID: projID,
					Kind: domain.RequestEventWorkBlocked, Participant: card1, BlockSource: domain.RequestBlockSourceACP,
				}},
				NextAfter: 1, HasMore: false,
			})
		case "/v1/requests/by-number/20":
			_ = json.NewEncoder(w).Encode(domain.RequestNumberLookup{ShortID: 20, RequestID: reqID, ProjectID: projID, State: "in_progress"})
		case "/acp/v1/requests/" + reqID:
			_ = json.NewEncoder(w).Encode(domain.Request{ID: reqID, ShortID: 20, ProjectID: projID, State: "in_progress"})
		case "/acp/v1/requests/" + reqID + "/cards":
			c1, _ := json.Marshal(domain.RequestCard{ID: card1, RequestID: reqID, Title: "Backend"})
			c2, _ := json.Marshal(domain.RequestCard{ID: card2, RequestID: reqID, Title: "Frontend"})
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []json.RawMessage{c1, c2}, "next_after": 0})
		case "/acp/v1/requests/" + reqID + "/switch-executor":
			switchCalls.Add(1)
			var in domain.SwitchExecutorInput
			_ = json.NewDecoder(r.Body).Decode(&in)
			idem := r.Header.Get("Idempotency-Key")
			if prev, exists := committedKeys[idem]; exists {
				if prev != in {
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(apiErrorBody{Code: "conflict", Message: "idempotency key reused with different payload"})
					return
				}
				_ = json.NewEncoder(w).Encode(domain.SwitchExecutorResult{
					ID:                    uuid.NewV4().String(),
					Override:              domain.RequestProfileOverride{ScopeKind: "participant", ScopeValue: card1, ProfileName: in.Profile, AttemptNo: 2},
					UnblockedParticipants: []string{card1},
				})
				return
			}
			if in.ExpectedBlockEventID != evB || in.Version != strings.Repeat("b", 64) {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(apiErrorBody{Code: "conflict", Message: "expected_block_event_id mismatch (block changed A->B)"})
				return
			}
			committedKeys[idem] = in
			_ = json.NewEncoder(w).Encode(domain.SwitchExecutorResult{
				ID:                    uuid.NewV4().String(),
				Override:              domain.RequestProfileOverride{ScopeKind: "participant", ScopeValue: card1, ProfileName: in.Profile, AttemptNo: 2},
				UnblockedParticipants: []string{card1},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) {
		return localtest.Daemon(t, srv.URL), nil
	}

	assertRetryScenarios(t, tokFile, reqID, card1, evA, evB, &switchCalls)
}

func assertRetryScenarios(t *testing.T, tokFile, reqID, card1, evA, evB string, switchCalls *atomic.Int32) {
	t.Helper()
	// 1. Positional-first multi-card request without --card or --role -> exit 2 BEFORE any POST!
	var out, errOut bytes.Buffer
	rc := retryCmd([]string{"20", "--agent", "dev-alt", "--token-file", tokFile}, &out, &errOut)
	if rc != 2 || switchCalls.Load() != 0 || !strings.Contains(errOut.String(), "--card") {
		t.Fatalf("multi-card retry without --card/--role must reject before POST: rc=%d calls=%d err=%q", rc, switchCalls.Load(), errOut.String())
	}

	// 2. Stale explicit block_event_id A when current block is B -> HTTP 409, NO automatic retry (exactly 1 POST).
	out.Reset()
	errOut.Reset()
	rc = retryCmd([]string{"20", "--agent", "dev-alt", "--card", card1, "--block-event-id", evA, "--token-file", tokFile}, &out, &errOut)
	if rc != 1 || switchCalls.Load() != 1 || !strings.Contains(errOut.String(), "409") {
		t.Fatalf("stale block_event_id must fail 409 without auto-retry: rc=%d calls=%d err=%q", rc, switchCalls.Load(), errOut.String())
	}

	// 3. Positional-first --role developer WITHOUT --block-event-id -> auto-discovers sole blocked developer card evB!
	out.Reset()
	errOut.Reset()
	replayKey := uuid.NewV4().String()
	rc = retryCmd([]string{"20", "--agent", "dev-alt", "--role", "developer", "--request-id", replayKey, "--token-file", tokFile}, &out, &errOut)
	if rc != 0 || switchCalls.Load() != 2 || !strings.Contains(out.String(), "dev-alt") {
		t.Fatalf("auto-discovered role developer retry failed: rc=%d calls=%d out=%q err=%q", rc, switchCalls.Load(), out.String(), errOut.String())
	}

	// 4. Exact recovery replay succeeds via store idempotent POST, while mismatched target/profile fails 409!
	out.Reset()
	errOut.Reset()
	rc = retryCmd([]string{"--request-id", replayKey, "--agent", "dev-alt", "--profile-version", strings.Repeat("b", 64), "--role", "developer", "--block-event-id", evB, "--token-file", tokFile, "--", reqID}, &out, &errOut)
	if rc != 0 || !strings.Contains(out.String(), "dev-alt") {
		t.Fatalf("exact recovery replay failed: rc=%d out=%q err=%q", rc, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	rc = retryCmd([]string{"--request-id", replayKey, "--agent", "dev-alt", "--profile-version", strings.Repeat("b", 64), "--card", card1, "--block-event-id", evB, "--token-file", tokFile, "--", reqID}, &out, &errOut)
	if rc != 1 || !strings.Contains(errOut.String(), "409") {
		t.Fatalf("reused key with mismatched payload must fail 409, not return false success: rc=%d out=%q err=%q", rc, out.String(), errOut.String())
	}
}

func TestArtelRetryImplicitBlockedCoordinatorOnSingleCardTeamRequest(t *testing.T) {
	tokFile, _ := writePrivateOwnerToken(t)
	origDiscover := discoverArtelDaemon
	t.Cleanup(func() { discoverArtelDaemon = origDiscover })

	projID := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	card1 := uuid.NewV4().String()
	coordEv := uuid.NewV4().String()

	var gotInput domain.SwitchExecutorInput
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/v1/projects":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []app.ProjectSummary{}})
		case "/v1/acp/profiles":
			_ = json.NewEncoder(w).Encode(app.ACPProfileCatalogResponse{
				ACPConfigLoaded: true,
				Profiles:        []acp.SafeRoleProfileSummary{{Name: "coord-alt", Version: strings.Repeat("c", 64)}},
			})
		case "/v1/overview":
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf: "2026-12-29T12:00:00Z", Projects: []store.OverviewProject{},
				OpenRequests: []store.OverviewOpenRequest{}, QueuedRequests: []store.OverviewOpenRequest{},
				DoneRequests: []store.OverviewDoneRequest{}, OpenQuestions: []store.OverviewQuestion{},
				Blockers: []store.OverviewBlocker{{
					ProjectID: projID, RequestID: reqID, Participant: domain.Coordinator, BlockSource: domain.RequestBlockSourceACP,
				}},
			})
		case "/acp/v1/events":
			_ = json.NewEncoder(w).Encode(store.RequestEventPage{
				Events: []domain.RequestEvent{{
					Seq: 1, EventID: coordEv, RequestID: reqID, ProjectID: projID,
					Kind: domain.RequestEventWorkBlocked, Participant: domain.Coordinator, BlockSource: domain.RequestBlockSourceACP,
				}},
				NextAfter: 1,
			})
		case "/v1/requests/by-number/30":
			_ = json.NewEncoder(w).Encode(domain.RequestNumberLookup{ShortID: 30, RequestID: reqID, ProjectID: projID, State: "in_progress"})
		case "/acp/v1/requests/" + reqID:
			_ = json.NewEncoder(w).Encode(domain.Request{ID: reqID, ShortID: 30, ProjectID: projID, State: "in_progress"})
		case "/acp/v1/requests/" + reqID + "/cards":
			c1, _ := json.Marshal(domain.RequestCard{ID: card1, RequestID: reqID, Title: "Only card"})
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []json.RawMessage{c1}, "next_after": 0})
		case "/acp/v1/requests/" + reqID + "/switch-executor":
			_ = json.NewDecoder(r.Body).Decode(&gotInput)
			_ = json.NewEncoder(w).Encode(domain.SwitchExecutorResult{
				ID:                    uuid.NewV4().String(),
				Override:              domain.RequestProfileOverride{ScopeKind: "role", ScopeValue: "coordinator", ProfileName: gotInput.Profile, AttemptNo: 2},
				UnblockedParticipants: []string{domain.Coordinator},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) {
		return localtest.Daemon(t, srv.URL), nil
	}

	var out, errOut bytes.Buffer
	rc := retryCmd([]string{"30", "--agent", "coord-alt", "--token-file", tokFile}, &out, &errOut)
	if rc != 0 || gotInput.Role != domain.ExecutorRoleCoordinator || gotInput.CardID != "" || gotInput.ExpectedBlockEventID != coordEv {
		t.Fatalf("implicit retry on blocked coordinator targeted wrong participant: rc=%d in=%+v out=%q err=%q", rc, gotInput, out.String(), errOut.String())
	}
}
