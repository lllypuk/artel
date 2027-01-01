package domain

import (
	"fmt"
	"strings"
)

// AcceptanceCheckKind distinguishes structural pre-close verification categories.
type AcceptanceCheckKind string

const (
	AcceptanceCheckKindArtifact    AcceptanceCheckKind = "artifact"
	AcceptanceCheckKindIntegration AcceptanceCheckKind = "integration"
	AcceptanceCheckKindBrowser     AcceptanceCheckKind = "browser"
)

// ValidAcceptanceCheckKind reports whether k is a supported acceptance check kind.
func ValidAcceptanceCheckKind(k AcceptanceCheckKind) bool {
	switch k {
	case AcceptanceCheckKindArtifact, AcceptanceCheckKindIntegration, AcceptanceCheckKindBrowser:
		return true
	default:
		return false
	}
}

// AcceptanceCheckSource identifies the allowed evidence producer for a required
// check. Agent self-reports are never accepted.
type AcceptanceCheckSource string

const (
	AcceptanceCheckSourceTrustedVerifier AcceptanceCheckSource = "trusted_verifier"
)

// ValidAcceptanceCheckSource reports whether s is a supported evidence source.
func ValidAcceptanceCheckSource(s AcceptanceCheckSource) bool {
	return s == AcceptanceCheckSourceTrustedVerifier
}

// AcceptanceCheckRunState is the durable lifecycle state of one check attempt.
type AcceptanceCheckRunState string

const (
	AcceptanceCheckQueued      AcceptanceCheckRunState = "queued"
	AcceptanceCheckRunning     AcceptanceCheckRunState = "running"
	AcceptanceCheckPassed      AcceptanceCheckRunState = "passed"
	AcceptanceCheckFailed      AcceptanceCheckRunState = "failed"
	AcceptanceCheckUnavailable AcceptanceCheckRunState = "unavailable"
	AcceptanceCheckTimedOut    AcceptanceCheckRunState = "timed_out"
	AcceptanceCheckError       AcceptanceCheckRunState = "error"
	AcceptanceCheckInterrupted AcceptanceCheckRunState = "interrupted"
	AcceptanceCheckCancelled   AcceptanceCheckRunState = "cancelled"
)

// ValidAcceptanceCheckRunState reports whether s is a supported run state.
func ValidAcceptanceCheckRunState(s AcceptanceCheckRunState) bool {
	switch s {
	case AcceptanceCheckQueued,
		AcceptanceCheckRunning,
		AcceptanceCheckPassed,
		AcceptanceCheckFailed,
		AcceptanceCheckUnavailable,
		AcceptanceCheckTimedOut,
		AcceptanceCheckError,
		AcceptanceCheckInterrupted,
		AcceptanceCheckCancelled:
		return true
	default:
		return false
	}
}

// IsActive reports whether the run is still queued or executing.
func (s AcceptanceCheckRunState) IsActive() bool {
	return s == AcceptanceCheckQueued || s == AcceptanceCheckRunning
}

// IsBlocking reports whether the run represents a non-passing terminal outcome.
func (s AcceptanceCheckRunState) IsBlocking() bool {
	switch s {
	case AcceptanceCheckFailed,
		AcceptanceCheckUnavailable,
		AcceptanceCheckTimedOut,
		AcceptanceCheckError,
		AcceptanceCheckInterrupted:
		return true
	default:
		return false
	}
}

// RequestAcceptanceStatus summarizes whether a request's required acceptance
// checks are satisfied for its current target revision.
type RequestAcceptanceStatus string

const (
	AcceptanceStatusNotRequired       RequestAcceptanceStatus = "not_required"
	AcceptanceStatusAwaitingChecks    RequestAcceptanceStatus = "awaiting_checks"
	AcceptanceStatusChecksRunning     RequestAcceptanceStatus = "checks_running"
	AcceptanceStatusChecksFailed      RequestAcceptanceStatus = "checks_failed"
	AcceptanceStatusChecksUnavailable RequestAcceptanceStatus = "checks_unavailable"
	AcceptanceStatusChecksPassed      RequestAcceptanceStatus = "checks_passed"
	AcceptanceStatusChecksWaived      RequestAcceptanceStatus = "checks_waived"
)

const MaxAcceptanceChecksPerRequest = 16

// AcceptanceCheckSpec defines one required pre-close check criterion.
type AcceptanceCheckSpec struct {
	ID      string                `json:"id"`
	Kind    AcceptanceCheckKind   `json:"kind"`
	Source  AcceptanceCheckSource `json:"source"`
	Profile string                `json:"profile"`
}

// RequestAcceptanceCriteria pins a versioned set of required checks on a request.
type RequestAcceptanceCriteria struct {
	Version int64                 `json:"version"`
	Checks  []AcceptanceCheckSpec `json:"checks"`
}

// AcceptanceCheckRun records one durable execution attempt of one required check
// for an exact (project, request, criteria_version, revision, cards) snapshot.
type AcceptanceCheckRun struct {
	ID              string                  `json:"id"`
	RequestID       string                  `json:"request_id"`
	ProjectID       string                  `json:"project_id"`
	RunGroupID      string                  `json:"run_group_id"`
	Attempt         int                     `json:"attempt"`
	CriteriaVersion int64                   `json:"criteria_version"`
	CheckID         string                  `json:"check_id"`
	Kind            AcceptanceCheckKind     `json:"kind"`
	Source          AcceptanceCheckSource   `json:"source"`
	Profile         string                  `json:"profile"`
	Revision        string                  `json:"revision"`
	Cards           []VerifiedCard          `json:"cards,omitempty"`
	ConfigDigest    string                  `json:"config_digest,omitempty"`
	State           AcceptanceCheckRunState `json:"state"`
	ExitCode        *int                    `json:"exit_code,omitempty"`
	Summary         string                  `json:"summary,omitempty"`
	SupersededBy    string                  `json:"superseded_by,omitempty"`
	RequestedBy     string                  `json:"requested_by"`
	CreatedAt       string                  `json:"created_at"`
	StartedAt       string                  `json:"started_at,omitempty"`
	FinishedAt      string                  `json:"finished_at,omitempty"`
}

// AcceptanceCheckWaiver records an explicit owner-authored audit exception for
// one check on one exact (criteria_version, revision). Waivers never count as
// passing runs.
type AcceptanceCheckWaiver struct {
	ID              string `json:"id"`
	RequestID       string `json:"request_id"`
	ProjectID       string `json:"project_id"`
	CriteriaVersion int64  `json:"criteria_version"`
	CheckID         string `json:"check_id"`
	Revision        string `json:"revision"`
	Scope           string `json:"scope"`
	Reason          string `json:"reason"`
	WaivedBy        string `json:"waived_by"`
	CreatedAt       string `json:"created_at"`
}

// AcceptanceCheckOutcome summarizes the effective state of one required check
// relative to a target revision.
type AcceptanceCheckOutcome struct {
	CheckID      string                `json:"check_id"`
	Kind         AcceptanceCheckKind   `json:"kind"`
	Source       AcceptanceCheckSource `json:"source"`
	Profile      string                `json:"profile"`
	Status       string                `json:"status"`
	RunID        string                `json:"run_id,omitempty"`
	WaiverID     string                `json:"waiver_id,omitempty"`
	Revision     string                `json:"revision,omitempty"`
	Summary      string                `json:"summary,omitempty"`
	WaiverScope  string                `json:"waiver_scope,omitempty"`
	WaiverReason string                `json:"waiver_reason,omitempty"`
}

// RequestAcceptanceSnapshot is the full inspection view returned by the
// acceptance checks read endpoints.
type RequestAcceptanceSnapshot struct {
	RequestID        string                     `json:"request_id"`
	ProjectID        string                     `json:"project_id"`
	Criteria         *RequestAcceptanceCriteria `json:"criteria,omitempty"`
	Status           RequestAcceptanceStatus    `json:"status"`
	Progress         *RequestProgressSummary    `json:"progress,omitempty"`
	Revision         string                     `json:"revision,omitempty"`
	Checks           []AcceptanceCheckOutcome   `json:"checks"`
	Runs             []AcceptanceCheckRun       `json:"runs"`
	RunsNextAfter    int64                      `json:"runs_next_after,omitempty"`
	Waivers          []AcceptanceCheckWaiver    `json:"waivers"`
	WaiversNextAfter int64                      `json:"waivers_next_after,omitempty"`
	Truncated        bool                       `json:"truncated,omitempty"`
}

// ValidAcceptanceCheckID reports whether id is a canonical check identifier.
func ValidAcceptanceCheckID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isLowerNum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 && !isLowerNum {
			return false
		}
		if !isLowerNum && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// ValidAcceptanceCheckProfile reports whether profile is a safe named profile ID.
func ValidAcceptanceCheckProfile(profile string) bool {
	if len(profile) == 0 || len(profile) > 64 || strings.Contains(profile, "..") {
		return false
	}
	for i := 0; i < len(profile); i++ {
		c := profile[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 && !isAlphaNum {
			return false
		}
		if !isAlphaNum && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// ValidateAcceptanceCheckSpecs validates and normalizes a list of required check specs.
func ValidateAcceptanceCheckSpecs(specs []AcceptanceCheckSpec) ([]AcceptanceCheckSpec, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	if len(specs) > MaxAcceptanceChecksPerRequest {
		return nil, Invalid(fmt.Sprintf("at most %d acceptance checks allowed", MaxAcceptanceChecksPerRequest))
	}
	seen := make(map[string]struct{}, len(specs))
	out := make([]AcceptanceCheckSpec, len(specs))
	for i, s := range specs {
		if !ValidAcceptanceCheckID(s.ID) {
			return nil, Invalid(fmt.Sprintf("invalid acceptance check id %q", s.ID))
		}
		if _, dup := seen[s.ID]; dup {
			return nil, Invalid(fmt.Sprintf("duplicate acceptance check id %q", s.ID))
		}
		seen[s.ID] = struct{}{}
		if !ValidAcceptanceCheckKind(s.Kind) {
			return nil, Invalid(fmt.Sprintf("invalid acceptance check kind %q (expected artifact, integration or browser)", s.Kind))
		}
		src := s.Source
		if strings.TrimSpace(string(src)) == "" {
			src = AcceptanceCheckSourceTrustedVerifier
		}
		if !ValidAcceptanceCheckSource(src) {
			return nil, Invalid(fmt.Sprintf("unsupported acceptance check source %q (expected trusted_verifier)", src))
		}
		if !ValidAcceptanceCheckProfile(s.Profile) {
			return nil, Invalid(fmt.Sprintf("invalid acceptance check profile %q", s.Profile))
		}
		out[i] = AcceptanceCheckSpec{
			ID:      s.ID,
			Kind:    s.Kind,
			Source:  src,
			Profile: s.Profile,
		}
	}
	return out, nil
}

// MergeProjectAndRequestAcceptanceChecks enforces that a request preserves all
// project baseline required checks (without weakening kind/source/profile) while
// allowing the initiator to append additional checks up to the request cap.
func MergeProjectAndRequestAcceptanceChecks(projectPolicy, requested []AcceptanceCheckSpec) ([]AcceptanceCheckSpec, error) {
	base, err := ValidateAcceptanceCheckSpecs(projectPolicy)
	if err != nil {
		return nil, err
	}
	req, err := ValidateAcceptanceCheckSpecs(requested)
	if err != nil {
		return nil, err
	}
	if len(base) == 0 {
		return req, nil
	}
	if len(req) == 0 {
		return base, nil
	}
	byID := make(map[string]AcceptanceCheckSpec, len(base))
	out := make([]AcceptanceCheckSpec, 0, len(base)+len(req))
	for _, b := range base {
		byID[b.ID] = b
		out = append(out, b)
	}
	for _, r := range req {
		if b, exists := byID[r.ID]; exists {
			if b != r {
				return nil, Conflict(fmt.Sprintf("request cannot weaken or alter project baseline acceptance check %q", r.ID))
			}
			continue
		}
		out = append(out, r)
	}
	if len(out) > MaxAcceptanceChecksPerRequest {
		return nil, Invalid(fmt.Sprintf("combined project and request acceptance checks exceed limit %d", MaxAcceptanceChecksPerRequest))
	}
	return out, nil
}
