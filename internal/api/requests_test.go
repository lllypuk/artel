package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

type workAPI struct {
	t             *testing.T
	store         *store.Store
	handler       http.Handler
	project, path string
	owner         app.RequestCredential
}

func (f *workAPI) reopen() {
	f.t.Helper()
	if f.store != nil {
		if err := f.store.Close(); err != nil {
			f.t.Fatal(err)
		}
	}
	var err error
	f.store, err = store.Open(f.t.Context(), f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	f.handler = Protect(f.owner.Token, "127.0.0.1:7331", New(f.t.Context(), f.store))
}

func (f *workAPI) call(who app.RequestCredential, method, path, key string, body any, status int) []byte {
	f.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "127.0.0.1:7331"
		r.Header.Set("Authorization", "Bearer "+who.Token)
		if who.Participant != "" {
			r.Header.Set("X-Artel-Participant", who.Participant)
		}
		f.handler.ServeHTTP(w, r)
	})
	return request(f.t, h, method, path, string(data), key, status)
}

func workDecode[T any](t *testing.T, data []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestRequestRoleLifecycleAndRestart(t *testing.T) {
	f := workAPI{t: t, path: filepath.Join(t.TempDir(), "artel.sqlite"), owner: app.RequestCredential{Token: "test-owner"}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	f.project = eventProject(t, f.store)
	create := func() domain.Request {
		return workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{"project_id": f.project, "goal": "Explicit goal"}, 200))
	}
	r, other := create(), create()
	path := "/acp/v1/requests/" + r.ID
	otherPath := "/acp/v1/requests/" + other.ID
	if r.Goal != "Explicit goal" || r.State != "todo" || r.Result != nil {
		t.Fatal(r)
	}
	credential := func(path, part string) app.RequestCredential {
		return workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/"+part, "", nil, 200))
	}
	coord := credential(path, domain.Coordinator)
	start := map[string]string{}
	f.call(f.owner, "POST", path+"/start", uuid.NewV4().String(), start, 403)
	f.call(coord, "POST", path+"/start", uuid.NewV4().String(), start, 200)
	card := workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards", uuid.NewV4().String(), map[string]string{"title": "Build"}, 200))
	dep := workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards", uuid.NewV4().String(), map[string]any{"title": "Check", "depends_on": []string{card.ID}}, 200))
	dev := credential(path, card.Developer)
	depDev := credential(path, dep.Developer)
	f.call(dev, "GET", "/v1/snapshot", "", nil, 401)
	f.call(dev, "GET", otherPath, "", nil, 401)
	f.call(dev, "GET", path+"/credentials/coordinator", "", nil, 403)
	f.call(dev, "GET", path+"/cards/"+dep.ID, "", nil, 403)
	page := workDecode[store.RequestPage](t, f.call(dev, "GET", path+"/cards", "", nil, 200))
	if len(page.Items) != 1 || workDecode[domain.RequestCard](t, page.Items[0]).ID != card.ID {
		t.Fatal("developer board not scoped")
	}
	key := uuid.NewV4().String()
	message := map[string]string{"recipient": "coordinator", "text": "Which fixture?"}
	first := f.call(dev, "POST", path+"/channel", key, message, 200)
	msg := workDecode[domain.ChannelMessage](t, first)
	if msg.Author != card.ID || msg.Recipient != "coordinator" || msg.RequestID != r.ID {
		t.Fatal(msg)
	}
	f.call(dev, "POST", otherPath+"/channel", key, message, 401)
	f.call(depDev, "POST", path+"/channel", key, message, 409)
	f.call(dev, "POST", path+"/channel", key, map[string]string{"recipient": "coordinator", "text": "Changed"}, 409)
	f.call(coord, "POST", path+"/channel", uuid.NewV4().String(), map[string]string{"recipient": card.ID, "text": "Use local fixture"}, 200)
	trans := func(who app.RequestCredential, id, state string, version int64, extra map[string]string, want int) {
		t.Helper()
		body := map[string]any{"state": state, "expected_version": version}
		for k, v := range extra {
			body[k] = v
		}
		f.call(who, "POST", path+"/cards/"+id+"/transition", uuid.NewV4().String(), body, want)
	}
	trans(depDev, dep.ID, "development", 1, nil, 409)
	trans(dev, dep.ID, "development", 1, nil, 403)
	trans(dev, card.ID, "development", 1, nil, 200)
	oldSHA := strings.Repeat("a", 40)
	sha := strings.Repeat("b", 40)
	trans(dev, card.ID, "review", 2, map[string]string{"revision": oldSHA}, 200)
	trans(coord, card.ID, "development", 3, nil, 400)
	trans(coord, card.ID, "development", 3, map[string]string{"reason": "Fixture fails review"}, 200)
	trans(dev, card.ID, "review", 4, nil, 400)
	trans(dev, card.ID, "review", 4, map[string]string{"revision": sha}, 200)
	trans(dev, card.ID, "done", 5, nil, 200)
	trans(coord, dep.ID, "done", 1, map[string]string{"reason": "Verified the fixture against the card", "revision": sha}, 200)
	decision := workDecode[domain.RequestDecision](t, f.call(coord, "POST", path+"/decisions", uuid.NewV4().String(), map[string]any{"question": "Which spelling?", "options": []string{"one", "two"}, "recommendation": "one", "scope": "public flag"}, 200))
	integrated := strings.Repeat("c", 40)
	closeBody := map[string]any{"revision": integrated, "verification": "CLI scenario passed on this revision", "card_versions": []string{card.ID + "@6", dep.ID + "@2"}}
	f.call(coord, "POST", path+"/close", uuid.NewV4().String(), closeBody, 409)
	f.reopen()
	if replay := f.call(dev, "POST", path+"/channel", key, message, 200); !bytes.Equal(replay, first) {
		t.Fatal("restart changed receipt")
	}
	f.checkChannelPage(path, depDev, card.ID)
	answerPath := path + "/decisions/" + decision.ID + "/answer"
	f.call(dev, "POST", answerPath, uuid.NewV4().String(), map[string]string{"choice": "two"}, 403)
	answered := workDecode[domain.RequestDecision](t, f.call(f.owner, "POST", answerPath, uuid.NewV4().String(), map[string]string{"choice": "two"}, 200))
	if answered.AnsweredBy != "owner" || answered.Scope != "public flag" || answered.Author != "coordinator" || answered.Recipient != "owner" {
		t.Fatal(answered)
	}
	f.call(coord, "POST", path+"/close", uuid.NewV4().String(), map[string]string{"revision": oldSHA, "verification": "stale revision"}, 409)
	f.call(coord, "POST", path+"/close", uuid.NewV4().String(), closeBody, 200)
	f.checkOutcome(path, card.ID, dev, integrated, closeBody["verification"].(string))
}

func (f *workAPI) checkChannelPage(path string, reader app.RequestCredential, recipient string) {
	t := f.t
	t.Helper()
	messages := workDecode[store.RequestPage](t, f.call(reader, "GET", path+"/channel?limit=1", "", nil, 200))
	if len(messages.Items) != 1 || messages.NextAfter == 0 {
		t.Fatal(messages)
	}
	last := workDecode[store.RequestPage](t, f.call(reader, "GET", path+"/channel?after="+strconv.FormatInt(messages.NextAfter, 10), "", nil, 200))
	if len(last.Items) != 1 || last.NextAfter != 0 || workDecode[domain.ChannelMessage](t, last.Items[0]).Recipient != recipient {
		t.Fatal(last)
	}
}

func (f *workAPI) checkOutcome(path, cardID string, dev app.RequestCredential, integrated, verification string) {
	t := f.t
	t.Helper()
	result := workDecode[domain.Request](t, f.call(dev, "GET", path, "", nil, 200))
	if result.State != "done" || result.Result == nil || len(result.Result.Cards) != 2 || result.Result.Revision != integrated || result.Result.Verification != verification {
		t.Fatal(result)
	}
	audit := workDecode[store.RequestPage](t, f.call(f.owner, "GET", path+"/cards/"+cardID+"/transitions", "", nil, 200))
	if len(audit.Items) != 5 || workDecode[domain.CardTransition](t, audit.Items[2]).Reason != "Fixture fails review" {
		t.Fatal(audit)
	}
}

func TestRequestBearerMustBeCanonicalAndDatabaseBound(t *testing.T) {
	s, h := fixture(t)
	const host = "127.0.0.1:7331"
	owner := "test-owner"
	handler := Protect(owner, host, h)
	id := uuid.NewV4().String()
	for _, auth := range []string{"test-owner", "bearer test-owner", "Bearer  test-owner", "Bearer " + app.NewRequestCredential(owner, uuid.NewV4().String(), id, "coordinator").Token} {
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Host = host
			r.Header.Set("Authorization", auth)
			if strings.Contains(auth, "Bearer ") {
				r.Header.Set("X-Artel-Participant", "coordinator")
			}
			handler.ServeHTTP(w, r)
		})
		request(t, h, "GET", "/acp/v1/requests/"+id, "", "", 401)
	}
	if _, err := s.RequestInstance(t.Context()); err != nil {
		t.Fatal(err)
	}
}
