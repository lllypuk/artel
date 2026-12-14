// Package blockreactions implements the owner-only binding/inspection client,
// strictly scoped external block-reaction client and SSE watcher, deterministic
// advisory analyzer, recovery guidance, and long-lived terminal-independent
// external agent for Artel Epic 4a.
package blockreactions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"uuid"
)

const (
	maxResponseBytes = 4 * 1024 * 1024
	maxListPageSize  = 500
)

var (
	// ErrResponseTooLarge indicates an HTTP JSON response exceeded maxResponseBytes.
	ErrResponseTooLarge = errors.New("API response exceeded maximum size")
	// ErrResetRequired indicates an instance mismatch or cursor ahead of the server log.
	ErrResetRequired = errors.New("event stream reset required")
	// ErrUnauthorized indicates the supplied credential was rejected or revoked.
	ErrUnauthorized = errors.New("credential rejected or revoked")
	// ErrRejected indicates a non-retryable 4xx/protocol client error.
	ErrRejected = errors.New("block reaction request rejected")
	// ErrCursorMismatch indicates saved cursor binding/instance conflicts with watch options.
	ErrCursorMismatch = errors.New("cursor file does not match watch options")
)

// APIError captures a structured public error returned by arteld.
type APIError struct {
	Status         int    `json:"-"`
	Code           string `json:"code"`
	Message        string `json:"message"`
	CurrentVersion int64  `json:"current_version,omitempty"`
}

// Error formats the HTTP status and sanitized error message.
func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status)
	}
	if e.Code != "" {
		return fmt.Sprintf("%s (HTTP %d)", e.Code, e.Status)
	}
	return fmt.Sprintf("API rejected request (HTTP %d)", e.Status)
}

type validationError struct{ msg string }

func (e validationError) Error() string { return e.msg }

type terminalError struct{ err error }

func (e terminalError) Error() string { return e.err.Error() }
func (e terminalError) Unwrap() error { return e.err }

// IsAPIError extracts a structured APIError if err wraps one.
func IsAPIError(err error) (*APIError, bool) {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr, true
	}
	return nil, false
}

// IsConflict reports whether err represents an HTTP 409 conflict.
func IsConflict(err error) bool {
	apiErr, ok := IsAPIError(err)
	return ok && apiErr.Status == http.StatusConflict
}

// IsNotFound reports whether err represents an HTTP 404 not found error.
func IsNotFound(err error) bool {
	apiErr, ok := IsAPIError(err)
	return ok && apiErr.Status == http.StatusNotFound
}

// IsUnauthorized reports whether err represents an HTTP 401 unauthorized error.
func IsUnauthorized(err error) bool {
	if errors.Is(err, ErrUnauthorized) {
		return true
	}
	apiErr, ok := IsAPIError(err)
	return ok && apiErr.Status == http.StatusUnauthorized
}

// IsResetRequired reports whether err indicates a cursor/instance reset error.
func IsResetRequired(err error) bool {
	if errors.Is(err, ErrResetRequired) {
		return true
	}
	apiErr, ok := IsAPIError(err)
	return ok && apiErr.Code == "reset_required"
}

// IsTransient reports whether err represents a transport, timeout, 429, or 5xx
// failure whose server outcome may be retryable or unknown.
func IsTransient(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrResponseTooLarge) ||
		errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrResetRequired) ||
		errors.Is(err, ErrRejected) || errors.Is(err, ErrCursorMismatch) {
		return false
	}
	var valErr validationError
	if errors.As(err, &valErr) {
		return false
	}
	if apiErr, ok := IsAPIError(err); ok {
		return apiErr.Status == http.StatusTooManyRequests || apiErr.Status >= http.StatusInternalServerError
	}
	return true
}

func isCanonicalUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u != uuid.Nil() && u.String() == s
}

func decodeAPIError(status int, data []byte) error {
	apiErr := &APIError{Status: status}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(apiErr); err != nil || dec.Decode(new(any)) != io.EOF || (apiErr.Code == "" && apiErr.Message == "") {
		return &APIError{Status: status, Message: http.StatusText(status)}
	}
	return apiErr
}

func decodeStrictJSON(data []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil || dec.Decode(new(any)) != io.EOF {
		return errors.New("invalid API JSON response")
	}
	return nil
}
