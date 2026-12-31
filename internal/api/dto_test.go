package api

import (
	"encoding/json"
	"testing"
	"uuid"
)

func TestWireSnapshotDoesNotLeakStorageShapes(t *testing.T) {
	s, h := fixture(t)
	p := eventProject(t, s)
	var snap snapshotDTO
	if err := json.Unmarshal(request(t, h, "GET", "/v1/snapshot", "", "", 200), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.InstanceID == "" || snap.EventSeq != 1 || len(snap.Projects) != 1 || snap.Projects[0].ID != p {
		t.Fatalf("snapshot DTO: %+v", snap)
	}
	request(t, h, "PATCH", "/v1/projects/"+p, `{"name":"Next name","expected_version":1}`, uuid.NewV4().String(), 200)
	if err := json.Unmarshal(request(t, h, "GET", "/v1/snapshot", "", "", 200), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.EventSeq != 2 || len(snap.Projects) != 1 || snap.Projects[0].Name != "Next name" || snap.Projects[0].Version != 2 {
		t.Fatalf("updated snapshot DTO: %+v", snap)
	}
}
