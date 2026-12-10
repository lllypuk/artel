// Package acp runs explicitly configured, trusted local ACP adapters.
package acp

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/lllypuk/artel/internal/local"
)

type Level struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

type Profile struct {
	Command   []string `json:"command"`
	Home      string   `json:"home"`
	Model     string   `json:"model"`
	Level     *Level   `json:"level,omitempty"`
	CodexPath string   `json:"codex_path,omitempty"`
}

type Project struct {
	Coordinator Profile `json:"coordinator"`
	Developer   Profile `json:"developer"`
}

type Config struct {
	Artelctl           string             `json:"artelctl"`
	TurnTimeoutSeconds int                `json:"turn_timeout_seconds"`
	Projects           map[string]Project `json:"projects"`
}

func absolute(path string) bool { return filepath.IsAbs(path) && filepath.Clean(path) == path }

func (p Profile) valid() bool {
	return len(p.Command) > 0 && absolute(p.Command[0]) && absolute(p.Home) && p.Model != "" &&
		(p.Level == nil || p.Level.ID != "" && p.Level.ID != "model" && p.Level.Value != "") && (p.CodexPath == "" || absolute(p.CodexPath))
}

func (p Profile) Key(cwd string) string {
	data, _ := json.Marshal(p)
	return fmt.Sprintf("%x", sha256.Sum256(append(append(data, 0), cwd...)))
}

func ReadConfig(path string) (Config, error) {
	var c Config
	data, err := local.ReadPrivateFile(path)
	if err != nil {
		return c, errors.New("ACP config must be a private absolute file")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err = d.Decode(&c); err != nil || d.Decode(&struct{}{}) != io.EOF {
		return c, errors.New("invalid ACP config JSON")
	}
	if c.TurnTimeoutSeconds == 0 {
		c.TurnTimeoutSeconds = 900
	}
	if !absolute(c.Artelctl) || c.TurnTimeoutSeconds < 1 || c.TurnTimeoutSeconds > 3600 || len(c.Projects) == 0 || len(c.Projects) > 64 {
		return c, errors.New("invalid ACP executable, project count or timeout")
	}
	for id, p := range c.Projects {
		parsed, err := uuid.Parse(id)
		if err != nil || parsed.String() != id || !p.Coordinator.valid() || !p.Developer.valid() {
			return c, errors.New("invalid ACP project ID or role profile")
		}
	}
	return c, nil
}
