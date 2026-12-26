// Package domain defines the manual panel's data and invariants, without I/O.
package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

type State string

const (
	Backlog    State = "backlog"
	Queued     State = "queued"
	InProgress State = "in_progress"
	Done       State = "done"
	Cancelled  State = "cancelled"
)

type ReviewMode string

const (
	ReviewModeCoordinator ReviewMode = "coordinator"
	ReviewModeRevmux      ReviewMode = "revmux"
)

// ValidReviewMode reports whether m is a supported project review mode.
func ValidReviewMode(m ReviewMode) bool {
	return m == ReviewModeCoordinator || m == ReviewModeRevmux
}

type Project struct {
	ID               string                `json:"id"`
	Name             string                `json:"name"`
	RootPath         string                `json:"root_path"`
	Description      string                `json:"description"`
	ReviewMode       ReviewMode            `json:"review_mode,omitempty"`
	AcceptanceChecks []AcceptanceCheckSpec `json:"acceptance_checks,omitempty"`
	Version          int64                 `json:"version"`
	QueueVersion     int64                 `json:"queue_version"`
	Archived         bool                  `json:"archived"`
	CreatedAt        string                `json:"created_at"`
	UpdatedAt        string                `json:"updated_at"`
}

// EffectiveReviewMode returns the project's configured review mode, defaulting
// to coordinator acceptance when unset.
func (p Project) EffectiveReviewMode() ReviewMode {
	if p.ReviewMode == ReviewModeRevmux {
		return ReviewModeRevmux
	}
	return ReviewModeCoordinator
}

type Task struct {
	ID                 string `json:"id"`
	ProjectID          string `json:"project_id"`
	Title              string `json:"title"`
	Description        string `json:"description"`
	AcceptanceCriteria string `json:"acceptance_criteria"`
	State              State  `json:"state"`
	Version            int64  `json:"version"`
	CreatedAt          string `json:"created_at"`
	UpdatedAt          string `json:"updated_at"`
}

// Error is safe for transport: no SQL, credentials or filesystem paths.
type Error struct {
	Code                   string `json:"code"`
	Message                string `json:"message"`
	CurrentVersion         int64  `json:"current_version,omitempty"`
	HasCurrentVersion      bool   `json:"-"`
	BlockingNotificationID string `json:"blocking_notification_id,omitempty"`
	BlockingCallbackID     string `json:"blocking_callback_id,omitempty"`
}

type wireError struct {
	Code                   string `json:"code"`
	Message                string `json:"message"`
	CurrentVersion         *int64 `json:"current_version,omitempty"`
	BlockingNotificationID string `json:"blocking_notification_id,omitempty"`
	BlockingCallbackID     string `json:"blocking_callback_id,omitempty"`
}

// MarshalJSON preserves current_version=0 for explicit version conflicts
// (such as plan version 0) while omitting current_version on non-version errors.
func (e Error) MarshalJSON() ([]byte, error) {
	w := wireError{
		Code:                   e.Code,
		Message:                e.Message,
		BlockingNotificationID: e.BlockingNotificationID,
		BlockingCallbackID:     e.BlockingCallbackID,
	}
	if e.HasCurrentVersion || e.CurrentVersion > 0 {
		v := e.CurrentVersion
		w.CurrentVersion = &v
	}
	return json.Marshal(w)
}

// UnmarshalJSON decodes a public Error object strictly, recording whether
// current_version was explicitly present (including 0).
func (e *Error) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("invalid domain error JSON")
	}
	var w wireError
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&w); err != nil || dec.Decode(new(any)) != io.EOF {
		return errors.New("invalid domain error JSON")
	}
	e.Code = w.Code
	e.Message = w.Message
	e.BlockingNotificationID = w.BlockingNotificationID
	e.BlockingCallbackID = w.BlockingCallbackID
	if w.CurrentVersion != nil {
		e.CurrentVersion = *w.CurrentVersion
		e.HasCurrentVersion = true
	} else {
		e.CurrentVersion = 0
		e.HasCurrentVersion = false
	}
	return nil
}

func (e *Error) Error() string      { return e.Message }
func Invalid(message string) error  { return &Error{Code: "invalid_request", Message: message} }
func Conflict(message string) error { return &Error{Code: "conflict", Message: message} }
func CheckVersion(expected, actual int64) error {
	if expected < 1 {
		return Invalid("positive expected version required")
	}
	if expected != actual {
		return &Error{Code: "conflict", Message: "version conflict", CurrentVersion: actual}
	}
	return nil
}

// ValidateText counts Unicode characters; whitespace-only required fields are invalid.
func ValidateText(s string, min, max int) error {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > max || (min > 0 && utf8.RuneCountInString(strings.TrimSpace(s)) < min) {
		return Invalid(fmt.Sprintf("text must contain %d to %d characters", min, max))
	}
	return nil
}

func CanTransition(from, to State) bool {
	switch from {
	case Backlog:
		return to == Cancelled
	case Queued:
		return to == InProgress || to == Cancelled
	case InProgress:
		return to == Done || to == Backlog || to == Cancelled
	case Done, Cancelled:
		return to == Backlog
	default:
		return false
	}
}
