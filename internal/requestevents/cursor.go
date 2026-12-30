// Package requestevents provides a reusable owner client, persistent cursor
// state, and deduplicating SSE watcher for autonomous request lifecycle events.
package requestevents

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

const cursorVersion = 1

// CursorState persists the watcher's stream identity, filter binding, and last
// processed event sequence in a private 0600 JSON file.
type CursorState struct {
	Version     int      `json:"version"`
	InstanceID  string   `json:"instance_id"`
	RequestID   string   `json:"request_id,omitempty"`
	ProjectID   string   `json:"project_id,omitempty"`
	Consumer    string   `json:"consumer,omitempty"`
	Kinds       []string `json:"kinds,omitempty"`
	LastSeq     int64    `json:"last_seq"`
	LastEventID string   `json:"last_event_id,omitempty"`
	UpdatedAt   string   `json:"updated_at"`
}

func isCanonicalUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u != uuid.Nil() && u.String() == s
}

// Validate checks that c carries a canonical cursor version, identifiers,
// non-negative sequence, and timestamp.
func (c CursorState) Validate() error {
	if c.Version != cursorVersion {
		return errors.New("unsupported cursor version")
	}
	if !isCanonicalUUID(c.InstanceID) {
		return errors.New("invalid cursor instance_id")
	}
	if c.RequestID != "" && !isCanonicalUUID(c.RequestID) {
		return errors.New("invalid cursor request_id")
	}
	if c.ProjectID != "" && !isCanonicalUUID(c.ProjectID) {
		return errors.New("invalid cursor project_id")
	}
	if c.Consumer != "" && !domain.ValidEventConsumer(c.Consumer) {
		return errors.New("invalid cursor consumer")
	}
	if len(c.Kinds) > 16 {
		return errors.New("too many cursor event kinds")
	}
	for i, k := range c.Kinds {
		if !domain.ValidRequestEventKind(k) {
			return errors.New("invalid cursor event kind")
		}
		if i > 0 && k <= c.Kinds[i-1] {
			return errors.New("cursor event kinds must be sorted and unique")
		}
	}
	if c.LastSeq < 0 {
		return errors.New("invalid cursor last_seq")
	}
	if c.LastSeq == 0 && c.LastEventID != "" {
		return errors.New("cursor last_event_id requires positive last_seq")
	}
	if c.LastEventID != "" && !isCanonicalUUID(c.LastEventID) {
		return errors.New("invalid cursor last_event_id")
	}
	if _, err := time.Parse(time.RFC3339Nano, c.UpdatedAt); err != nil {
		return errors.New("invalid cursor updated_at")
	}
	return nil
}

// LoadCursor reads and validates an existing private cursor file. If the file
// does not exist, it returns (CursorState{}, false, nil).
func LoadCursor(path string) (CursorState, bool, error) {
	if err := local.ValidatePrivateFileDestination(path); err != nil {
		return CursorState{}, false, err
	}
	if _, err := os.Lstat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return CursorState{}, false, nil
		}
		return CursorState{}, false, errors.New("unable to inspect cursor file")
	}
	data, err := local.ReadPrivateFile(path)
	if err != nil {
		return CursorState{}, false, err
	}
	var state CursorState
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&state); err != nil || dec.Decode(new(any)) != io.EOF {
		return CursorState{}, false, errors.New("invalid cursor file JSON")
	}
	if err := state.Validate(); err != nil {
		return CursorState{}, false, err
	}
	return state, true, nil
}

// SaveCursor validates and atomically writes state to path with mode 0600
// inside a private 0700 directory.
func SaveCursor(path string, state CursorState) error {
	if err := state.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return local.WritePrivateFile(path, append(data, '\n'), true)
}
