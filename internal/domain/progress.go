package domain

import "slices"

// CardAcceptanceStage separates intermediate card acceptance from verification
// and final request result readiness.
type CardAcceptanceStage string

const (
	CardAcceptanceNoCards     CardAcceptanceStage = "no_cards"
	CardAcceptanceInProgress  CardAcceptanceStage = "in_progress"
	CardAcceptanceAllAccepted CardAcceptanceStage = "all_accepted"
)

// VerificationReadiness reports whether a request is eligible for pre-close
// acceptance checks, actively running them, blocked by failure/environment, or
// satisfied on the current candidate revision.
type VerificationReadiness string

const (
	VerificationNotRequired       VerificationReadiness = "not_required"
	VerificationNotReadyForChecks VerificationReadiness = "not_ready_for_checks"
	VerificationReadyForChecks    VerificationReadiness = "ready_for_checks"
	VerificationChecksRunning     VerificationReadiness = "checks_running"
	VerificationChecksFailed      VerificationReadiness = "checks_failed"
	VerificationEnvUnavailable    VerificationReadiness = "environment_unavailable"
	VerificationChecksSatisfied   VerificationReadiness = "checks_satisfied"
)

// EnvironmentAvailability distinguishes unavailable verifier/runtime tooling
// from code/test failures.
type EnvironmentAvailability string

const (
	EnvironmentAvailable   EnvironmentAvailability = "available"
	EnvironmentUnavailable EnvironmentAvailability = "unavailable"
)

// ResultReadiness reports whether the request's final verified result is ready,
// awaiting verification, blocked by environment unavailability, ready to close,
// or closed outside Artel.
type ResultReadiness string

const (
	ResultNotReady             ResultReadiness = "not_ready"
	ResultAwaitingVerification ResultReadiness = "awaiting_verification"
	ResultEnvUnavailable       ResultReadiness = "environment_unavailable"
	ResultReadyToClose         ResultReadiness = "ready_to_close"
	ResultReady                ResultReadiness = "ready"
	ResultClosedExternal       ResultReadiness = "closed_external"
	ResultPlanRejected         ResultReadiness = "rejected"
)

// RequestProgressSummary is the unified read-only projection separating card
// acceptance, verification readiness, environment availability, and final
// result readiness across API, CLI, reports, and TUI.
type RequestProgressSummary struct {
	CardsAcceptance               CardAcceptanceStage     `json:"cards_acceptance"`
	TotalCards                    int                     `json:"total_cards"`
	AcceptedCards                 int                     `json:"accepted_cards"`
	ReworkCards                   int                     `json:"rework_cards"`
	ReverifyCards                 int                     `json:"reverify_cards"`
	PendingConsultationCards      int                     `json:"pending_consultation_cards"`
	VerificationReadiness         VerificationReadiness   `json:"verification_readiness"`
	ChecksTotal                   int                     `json:"checks_total"`
	ChecksPassed                  int                     `json:"checks_passed"`
	ChecksWaived                  int                     `json:"checks_waived"`
	ChecksFailed                  int                     `json:"checks_failed"`
	ChecksUnavailable             int                     `json:"checks_unavailable"`
	ReviewRequired                bool                    `json:"review_required"`
	ReviewSatisfied               bool                    `json:"review_satisfied"`
	EnvironmentStatus             EnvironmentAvailability `json:"environment_status"`
	EnvironmentUnavailableReasons []string                `json:"environment_unavailable_reasons,omitempty"`
	ResultReadiness               ResultReadiness         `json:"result_readiness"`
}

// RequestProgressInput carries the durable facts needed to compute a
// RequestProgressSummary without duplicating stage logic across layers.
type RequestProgressInput struct {
	State                     string
	HasResult                 bool
	Blocked                   bool
	CheckAdmissionBlocked     bool
	TotalCards                int
	AcceptedCards             int
	ReworkCards               int
	ReverifyCards             int
	PendingConsultationCards  int
	HasCandidateRevision      bool
	ActiveChecksRunning       bool
	PerCardChecks             bool
	VerifierUnavailableReason string
	ChecksTotal               int
	CheckOutcomes             []AcceptanceCheckOutcome
	ReviewRequired            bool
	ReviewSatisfied           bool
}

// BuildRequestProgressSummary deterministically derives the four separated
// readiness dimensions from durable request facts.
func BuildRequestProgressSummary(in RequestProgressInput) RequestProgressSummary {
	out := RequestProgressSummary{
		TotalCards:               in.TotalCards,
		AcceptedCards:            in.AcceptedCards,
		ReworkCards:              in.ReworkCards,
		ReverifyCards:            in.ReverifyCards,
		PendingConsultationCards: in.PendingConsultationCards,
		ChecksTotal:              in.ChecksTotal,
		ReviewRequired:           in.ReviewRequired,
		ReviewSatisfied:          in.ReviewSatisfied,
		EnvironmentStatus:        EnvironmentAvailable,
		CardsAcceptance:          classifyCardAcceptance(in.TotalCards, in.AcceptedCards),
	}
	running := tallyCheckOutcomes(&out, in.CheckOutcomes) || in.ActiveChecksRunning
	out.VerificationReadiness = classifyVerificationReadiness(in, out, running)
	if out.VerificationReadiness == VerificationEnvUnavailable && in.VerifierUnavailableReason != "" {
		out.EnvironmentStatus = EnvironmentUnavailable
		if !slices.Contains(out.EnvironmentUnavailableReasons, in.VerifierUnavailableReason) {
			out.EnvironmentUnavailableReasons = append(out.EnvironmentUnavailableReasons, in.VerifierUnavailableReason)
			slices.Sort(out.EnvironmentUnavailableReasons)
		}
	}
	out.ResultReadiness = classifyResultReadiness(in, out)
	return out
}

func classifyCardAcceptance(totalCards, acceptedCards int) CardAcceptanceStage {
	switch {
	case totalCards <= 0:
		return CardAcceptanceNoCards
	case acceptedCards == totalCards:
		return CardAcceptanceAllAccepted
	default:
		return CardAcceptanceInProgress
	}
}

func tallyCheckOutcomes(out *RequestProgressSummary, outcomes []AcceptanceCheckOutcome) (running bool) {
	var unavailReasons []string
	for _, oc := range outcomes {
		switch oc.Status {
		case string(AcceptanceCheckPassed):
			out.ChecksPassed++
		case "waived":
			out.ChecksWaived++
		case string(AcceptanceCheckQueued), string(AcceptanceCheckRunning):
			running = true
		case string(AcceptanceCheckUnavailable),
			string(AcceptanceCheckTimedOut),
			string(AcceptanceCheckError),
			string(AcceptanceCheckInterrupted):
			out.ChecksUnavailable++
			reason := oc.CheckID
			if oc.Summary != "" {
				reason = oc.CheckID + ": " + oc.Summary
			}
			unavailReasons = append(unavailReasons, reason)
		case string(AcceptanceCheckFailed):
			out.ChecksFailed++
		}
	}
	if out.ChecksUnavailable > 0 {
		slices.Sort(unavailReasons)
		out.EnvironmentStatus = EnvironmentUnavailable
		out.EnvironmentUnavailableReasons = unavailReasons
	}
	return running
}

func classifyVerificationReadiness(in RequestProgressInput, out RequestProgressSummary, running bool) VerificationReadiness {
	if in.PerCardChecks {
		return classifyPerCardVerificationReadiness(in, out, running)
	}
	switch {
	case in.ChecksTotal <= 0:
		return VerificationNotRequired
	case in.State == "done" && in.HasResult:
		return VerificationChecksSatisfied
	case in.State == "todo" || out.CardsAcceptance != CardAcceptanceAllAccepted:
		return VerificationNotReadyForChecks
	case running:
		return VerificationChecksRunning
	case out.ChecksUnavailable > 0:
		return VerificationEnvUnavailable
	case out.ChecksFailed > 0:
		return VerificationChecksFailed
	case in.HasCandidateRevision && out.ChecksPassed+out.ChecksWaived == in.ChecksTotal:
		return VerificationChecksSatisfied
	case in.VerifierUnavailableReason != "":
		return VerificationEnvUnavailable
	case in.CheckAdmissionBlocked:
		return VerificationNotReadyForChecks
	default:
		return VerificationReadyForChecks
	}
}

func classifyPerCardVerificationReadiness(in RequestProgressInput, out RequestProgressSummary, running bool) VerificationReadiness {
	switch {
	case in.ChecksTotal <= 0:
		return VerificationNotRequired
	case in.State == "done" && in.HasResult:
		return VerificationChecksSatisfied
	case running:
		return VerificationChecksRunning
	case out.ChecksUnavailable > 0:
		return VerificationEnvUnavailable
	case out.ChecksFailed > 0:
		return VerificationChecksFailed
	case in.HasCandidateRevision && out.ChecksPassed+out.ChecksWaived == in.ChecksTotal:
		return VerificationChecksSatisfied
	case in.VerifierUnavailableReason != "":
		return VerificationEnvUnavailable
	default:
		return VerificationNotReadyForChecks
	}
}

func classifyResultReadiness(in RequestProgressInput, out RequestProgressSummary) ResultReadiness {
	switch {
	case in.State == "done" && in.HasResult:
		return ResultReady
	case in.State == RequestClosedExternal:
		return ResultClosedExternal
	case in.State == RequestPlanRejected:
		return ResultPlanRejected
	case out.VerificationReadiness == VerificationEnvUnavailable:
		return ResultEnvUnavailable
	case in.State == "todo" || out.CardsAcceptance != CardAcceptanceAllAccepted || in.Blocked:
		return ResultNotReady
	case in.ActiveChecksRunning ||
		(in.ChecksTotal > 0 && out.VerificationReadiness != VerificationChecksSatisfied) ||
		(in.ReviewRequired && !in.ReviewSatisfied):
		return ResultAwaitingVerification
	default:
		return ResultReadyToClose
	}
}
