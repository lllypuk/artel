package acp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lllypuk/artel/internal/local"
)

func TestConfigRequiresPrivateExplicitProjectProfiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	path := filepath.Join(dir, "profiles.json")
	id := uuid.NewString()
	p := Profile{Command: []string{"/test/adapter", "acp"}, Home: "/test/private", Model: "exact-model"}
	c := Config{Artelctl: "/test/artelctl", Projects: map[string]Project{id: {Coordinator: p, Developer: p}}}
	data, e := json.Marshal(c)
	if e != nil {
		t.Fatal(e)
	}
	if e = local.WritePrivateFile(path, data, false); e != nil {
		t.Fatal(e)
	}
	got, e := ReadConfig(path)
	if e != nil || got.Projects[id].Developer.Model != p.Model || got.TurnTimeoutSeconds != 900 {
		t.Fatal(got, e)
	}
	// #nosec G302 -- Deliberately weaken the synthetic fixture to test config rejection.
	if e = os.Chmod(path, 0o644); e != nil {
		t.Fatal(e)
	}
	if _, e = ReadConfig(path); e == nil {
		t.Fatal("accepted public config")
	}
	for _, invalid := range []Profile{
		{Command: []string{"adapter"}, Home: p.Home, Model: p.Model},
		{Command: p.Command, Home: p.Home},
		{Command: p.Command, Home: p.Home, Model: p.Model, Level: &Level{ID: "model", Value: "another"}},
	} {
		if invalid.valid() {
			t.Fatal("accepted unpinned or ambiguous role")
		}
	}
}
