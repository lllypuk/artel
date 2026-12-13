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
	"uuid"

	"github.com/lllypuk/artel/internal/local"
)

const (
	DefaultReviewTimeoutSeconds = 900
	MaxReviewTimeoutSeconds     = 3600
	DefaultReviewMaxRounds      = 3
	MaxReviewMaxRounds          = 5
	DefaultReviewInitialProfile = "hybrid"
	DefaultReviewConfirmProfile = "hybrid-final"
	DefaultReviewCodexSandbox   = "read-only"
)

type Level struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

type Profile struct {
	Command []string `json:"command"`
	Home    string   `json:"home"`
	Model   string   `json:"model"`
	Level   *Level   `json:"level,omitempty"`
}

// ReviewConfig configures the trusted local revmux execution environment for a
// project whose autonomous requests require external review.
type ReviewConfig struct {
	Binary         string   `json:"binary"`
	ConfigDir      string   `json:"config_dir"`
	Home           string   `json:"home"`
	PathDirs       []string `json:"path_dirs,omitempty"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty"`
	InitialProfile string   `json:"initial_profile,omitempty"`
	ConfirmProfile string   `json:"confirm_profile,omitempty"`
	MaxRounds      int      `json:"max_rounds,omitempty"`
	AgyBin         string   `json:"agy_bin,omitempty"`
	CodexSandbox   string   `json:"codex_sandbox,omitempty"`
}

type Project struct {
	Coordinator Profile       `json:"coordinator"`
	Developer   Profile       `json:"developer"`
	Review      *ReviewConfig `json:"review,omitempty"`
}

type Config struct {
	Artelctl           string             `json:"artelctl"`
	TurnTimeoutSeconds int                `json:"turn_timeout_seconds"`
	Projects           map[string]Project `json:"projects"`
}

func absolute(path string) bool { return filepath.IsAbs(path) && filepath.Clean(path) == path }

func (p Profile) valid() bool {
	return len(p.Command) > 0 && absolute(p.Command[0]) && absolute(p.Home) && p.Model != "" &&
		(p.Level == nil || p.Level.ID != "" && p.Level.ID != "model" && p.Level.Value != "")
}

func validReviewProfileName(name string) bool {
	if len(name) == 0 || len(name) > 64 || name[0] == '-' || name[0] == '.' {
		return false
	}
	for i := range len(name) {
		ch := name[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		if !isAlphaNum && ch != '.' && ch != '_' && ch != '-' {
			return false
		}
	}
	return true
}

func validCodexSandbox(mode string) bool {
	switch mode {
	case "read-only", "workspace-write", "danger-full-access":
		return true
	}
	return false
}

func (r *ReviewConfig) applyDefaults() {
	if r.TimeoutSeconds == 0 {
		r.TimeoutSeconds = DefaultReviewTimeoutSeconds
	}
	if r.MaxRounds == 0 {
		r.MaxRounds = DefaultReviewMaxRounds
	}
	if r.InitialProfile == "" {
		r.InitialProfile = DefaultReviewInitialProfile
	}
	if r.ConfirmProfile == "" {
		r.ConfirmProfile = DefaultReviewConfirmProfile
	}
	if r.CodexSandbox == "" {
		r.CodexSandbox = DefaultReviewCodexSandbox
	}
}

func (r *ReviewConfig) normalizeAndValidate() bool {
	if r == nil {
		return true
	}
	r.applyDefaults()
	if !absolute(r.Binary) || !absolute(r.ConfigDir) || !absolute(r.Home) || len(r.PathDirs) > 16 {
		return false
	}
	for _, dir := range r.PathDirs {
		if !absolute(dir) {
			return false
		}
	}
	if r.TimeoutSeconds < 1 || r.TimeoutSeconds > MaxReviewTimeoutSeconds ||
		r.MaxRounds < 1 || r.MaxRounds > MaxReviewMaxRounds ||
		(r.AgyBin != "" && !absolute(r.AgyBin)) {
		return false
	}
	return validCodexSandbox(r.CodexSandbox) && validReviewProfileName(r.InitialProfile) && validReviewProfileName(r.ConfirmProfile)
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
		if err != nil || parsed.String() != id || !p.Coordinator.valid() || !p.Developer.valid() || !p.Review.normalizeAndValidate() {
			return c, errors.New("invalid ACP project ID or role profile")
		}
		c.Projects[id] = p
	}
	return c, nil
}
