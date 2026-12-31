package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"unicode/utf8"
	"uuid"
)

func observerHash(v any) string {
	data, _ := json.Marshal(v) // All callers use concrete, marshalable DTOs.
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func observerUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u != uuid.Nil() && u.String() == s
}

func observerVerifier(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32 && strings.ToLower(s) == s
}

func validResultText(value string, max int, required bool) bool {
	return utf8.ValidString(value) && len(value) <= max && !strings.ContainsRune(value, 0) && (!required || strings.TrimSpace(value) != "")
}
