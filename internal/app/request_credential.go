package app

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// RequestCredential is handed to exactly one assignment. The HTTP adapter
// recomputes the token for the actual route and the current database identity.
type RequestCredential struct {
	RequestID   string `json:"request_id"`
	Participant string `json:"participant"`
	Token       string `json:"token"`
}

func NewRequestCredential(ownerToken, instanceID, requestID, participant string) RequestCredential {
	mac := hmac.New(sha256.New, []byte(ownerToken))
	mac.Write([]byte(strings.Join([]string{"artel-request-v1", instanceID, requestID, participant}, "\x00")))
	return RequestCredential{RequestID: requestID, Participant: participant, Token: hex.EncodeToString(mac.Sum(nil))}
}
