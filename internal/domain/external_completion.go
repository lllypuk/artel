package domain

import (
	"encoding/hex"
	"strings"
)

// ExternalAssistanceSource identifies the caller-declared source of help
// outside Artel. Owner credentials alone never prove human participation;
// omitting the source defaults to ExternalAssistanceUnknown.
type ExternalAssistanceSource string

const (
	ExternalAssistanceHuman          ExternalAssistanceSource = "human"
	ExternalAssistanceInitiatorAgent ExternalAssistanceSource = "initiator_agent"
	ExternalAssistanceUnknown        ExternalAssistanceSource = "unknown"
)

// ValidExternalAssistanceSource reports whether s is a supported declared
// assistance source.
func ValidExternalAssistanceSource(s ExternalAssistanceSource) bool {
	switch s {
	case ExternalAssistanceHuman, ExternalAssistanceInitiatorAgent, ExternalAssistanceUnknown:
		return true
	default:
		return false
	}
}

// ValidGitRevision reports whether rev is a canonical full lowercase hex Git
// commit hash (40-char SHA-1 or 64-char SHA-256). It checks syntax only and
// never queries Git or confirms existence or publication.
func ValidGitRevision(rev string) bool {
	if (len(rev) != 40 && len(rev) != 64) || strings.ToLower(rev) != rev {
		return false
	}
	_, err := hex.DecodeString(rev)
	return err == nil
}

// ExternalCompletionClaimed holds caller-declared facts about work finished
// outside Artel. Artel does not verify Git existence, publication, or authorship.
type ExternalCompletionClaimed struct {
	Revision         string                   `json:"revision"`
	AssistanceSource ExternalAssistanceSource `json:"assistance_source"`
}

// ExternalCompletionObserved holds server-observed facts recorded by arteld.
// RecordedByCredential records the API credential scope ("owner"), which does
// not prove human participation.
type ExternalCompletionObserved struct {
	RecordedAt           string `json:"recorded_at"`
	RecordedByCredential string `json:"recorded_by_credential"`
}

// ExternalCompletion records a single owner-submitted attestation that a
// request was finished outside Artel. It is strictly separate from request
// lifecycle state, blocks, standard acceptance, and autonomy metrics.
type ExternalCompletion struct {
	RequestID string                     `json:"request_id"`
	Claimed   ExternalCompletionClaimed  `json:"claimed"`
	Observed  ExternalCompletionObserved `json:"observed"`
}
