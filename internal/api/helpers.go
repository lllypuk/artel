package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const streamWriteTimeout = 2 * time.Second

func validateNestedDeliveryLimit(fields map[string]json.RawMessage) error {
	raw, ok := fields["delivery_limit"]
	if !ok {
		return nil
	}
	nested, err := decodeObject(raw)
	if err != nil {
		return err
	}
	allowed := []string{"publish_branch", "create_pull_request", "merge_target_branch", "release"}
	for name, value := range nested {
		if !slices.Contains(allowed, name) {
			return domain.Invalid("unknown JSON field")
		}
		trimmed := bytes.TrimSpace(value)
		if !bytes.Equal(trimmed, []byte("true")) && !bytes.Equal(trimmed, []byte("false")) {
			return domain.Invalid("invalid field type")
		}
	}
	return nil
}

// decodeResultJSON applies the API's strict JSON rules to payloads, rejecting
// nulls, duplicate keys, unknown fields, and invalid nested delivery_limit objects.
func decodeResultJSON(w http.ResponseWriter, r *http.Request, target any, allowed, required []string) bool {
	_, ok := decodeResultJSONFields(w, r, target, allowed, required)
	return ok
}

func decodeResultJSONFields(w http.ResponseWriter, r *http.Request, target any, allowed, required []string) (map[string]json.RawMessage, bool) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err != nil {
		Error(w, 413, "body_too_large", "request exceeds limit")
		return nil, false
	}
	if !utf8.Valid(data) {
		publicError(w, domain.Invalid("JSON must be UTF-8"))
		return nil, false
	}
	fields, err := decodeObject(data)
	if err != nil {
		publicError(w, err)
		return nil, false
	}
	for name := range fields {
		if !slices.Contains(allowed, name) {
			publicError(w, domain.Invalid("unknown JSON field"))
			return nil, false
		}
	}
	for _, name := range required {
		if _, ok := fields[name]; !ok {
			publicError(w, domain.Invalid("required JSON field missing"))
			return nil, false
		}
	}
	if err := validateNestedDeliveryLimit(fields); err != nil {
		publicError(w, err)
		return nil, false
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		publicError(w, domain.Invalid("invalid field type"))
		return nil, false
	}
	return fields, true
}

func resultMutation(r *http.Request) (store.Mutation, bool) {
	if len(r.Header.Values("Idempotency-Key")) != 1 || !validUUID(r.Header.Get("Idempotency-Key")) {
		return store.Mutation{}, false
	}
	return store.Mutation{Key: r.Header.Get("Idempotency-Key"), Method: r.Method, Path: r.URL.Path}, true
}
