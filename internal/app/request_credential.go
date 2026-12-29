package app

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/lllypuk/artel/internal/local"
)

// RequestCredential is handed to exactly one assignment. The HTTP adapter
// recomputes the token for the actual route and the current database identity.
// ACP turns receive a claim-bound credential whose Claim must match the active
// assignment claim in SQLite.
type RequestCredential struct {
	RequestID     string              `json:"request_id"`
	Participant   string              `json:"participant"`
	Claim         string              `json:"claim,omitempty"`
	ExecutionMode string              `json:"execution_mode,omitempty"`
	Token         string              `json:"token"`
	Daemon        *local.DaemonRecord `json:"daemon,omitempty"`
}

func NewRequestCredential(ownerToken, instanceID, requestID, participant string) RequestCredential {
	mac := hmac.New(sha256.New, []byte(ownerToken))
	mac.Write([]byte(strings.Join([]string{"artel-request-v1", instanceID, requestID, participant}, "\x00")))
	return RequestCredential{RequestID: requestID, Participant: participant, Token: hex.EncodeToString(mac.Sum(nil))}
}

// NewClaimCredential binds an ACP turn credential to its unique active claim ID
// so stale grants from earlier attempts are rejected once a turn ends or retries.
func NewClaimCredential(ownerToken, instanceID, requestID, participant, claim string) RequestCredential {
	mac := hmac.New(sha256.New, []byte(ownerToken))
	mac.Write([]byte(strings.Join([]string{"artel-request-claim-v1", instanceID, requestID, participant, claim}, "\x00")))
	return RequestCredential{RequestID: requestID, Participant: participant, Claim: claim, Token: hex.EncodeToString(mac.Sum(nil))}
}
