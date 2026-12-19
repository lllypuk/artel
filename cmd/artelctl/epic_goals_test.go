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
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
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
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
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
	} {
		var out, stderr bytes.Buffer
		code := run(append([]string{"epic-goals"}, args...), &out, &stderr)
		if code != 2 || out.Len() != 0 || stderr.Len() == 0 {
			t.Errorf("%v returned %d stdout=%q stderr=%q", args, code, out.String(), stderr.String())
		}
	}
	for _, args := range [][]string{{"--help"}, {"-h"}, {"create", "--help"}, {"decide", "-h"}, {"propose", "--help"}, {"show", "--help"}} {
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
