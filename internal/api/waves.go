package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const (
	waveEvalTimeout         = 30 * time.Second
	waveAdmissionNotStarted = "not_started"
	waveApprovalWarningText = "Approving this wave version authorizes future admission and execution of the listed ready items and project attachments once the wave admission mechanism is enabled."
	waveStatusNoticeText    = "Wave admission has not started yet; approving records owner authorization only and does not enqueue requests or start agents."
)

type waveAdmissionNoticeDTO struct {
	Status          string `json:"status"`
	Started         bool   `json:"started"`
	ApprovalWarning string `json:"approval_warning"`
	StatusNotice    string `json:"status_notice"`
}

type waveVersionDTO struct {
	domain.WaveVersion
	Admission waveAdmissionNoticeDTO `json:"admission"`
}

type waveCreateReceiptDTO struct {
	Wave    domain.Wave    `json:"wave"`
	Version waveVersionDTO `json:"version"`
}

type waveViewDTO struct {
	Wave               domain.Wave            `json:"wave"`
	CurrentVersion     waveVersionDTO         `json:"current_version"`
	Versions           []waveVersionDTO       `json:"versions"`
	Decisions          []domain.WaveDecision  `json:"decisions"`
	Events             []domain.WaveEvent     `json:"events"`
	NextVersionsAfter  int64                  `json:"next_versions_after"`
	HasMoreVersions    bool                   `json:"has_more_versions"`
	NextDecisionsAfter int64                  `json:"next_decisions_after"`
	HasMoreDecisions   bool                   `json:"has_more_decisions"`
	NextEventsAfter    int64                  `json:"next_events_after"`
	HasMoreEvents      bool                   `json:"has_more_events"`
	Admission          waveAdmissionNoticeDTO `json:"admission"`
}

type waveListDTO struct {
	Items []domain.Wave `json:"items"`
}

func currentWaveAdmissionNotice() waveAdmissionNoticeDTO {
	return waveAdmissionNoticeDTO{
		Status:          waveAdmissionNotStarted,
		Started:         false,
		ApprovalWarning: waveApprovalWarningText,
		StatusNotice:    waveStatusNoticeText,
	}
}

func wireWaveVersion(v domain.WaveVersion) waveVersionDTO {
	return waveVersionDTO{
		WaveVersion: v,
		Admission:   currentWaveAdmissionNotice(),
	}
}

func wireWaveVersionJSON(raw []byte) ([]byte, error) {
	var v domain.WaveVersion
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return json.Marshal(wireWaveVersion(v))
}

func wireWaveCreateReceiptJSON(raw []byte) ([]byte, error) {
	var rec domain.WaveCreateReceipt
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	return json.Marshal(waveCreateReceiptDTO{
		Wave:    rec.Wave,
		Version: wireWaveVersion(rec.Version),
	})
}

func wireWaveView(view domain.WaveView) waveViewDTO {
	versions := make([]waveVersionDTO, len(view.Versions))
	for i, v := range view.Versions {
		versions[i] = wireWaveVersion(v)
	}
	decisions := view.Decisions
	if decisions == nil {
		decisions = []domain.WaveDecision{}
	}
	events := view.Events
	if events == nil {
		events = []domain.WaveEvent{}
	}
	return waveViewDTO{
		Wave:               view.Wave,
		CurrentVersion:     wireWaveVersion(view.CurrentVersion),
		Versions:           versions,
		Decisions:          decisions,
		Events:             events,
		NextVersionsAfter:  view.NextVersionsAfter,
		HasMoreVersions:    view.HasMoreVersions,
		NextDecisionsAfter: view.NextDecisionsAfter,
		HasMoreDecisions:   view.HasMoreDecisions,
		NextEventsAfter:    view.NextEventsAfter,
		HasMoreEvents:      view.HasMoreEvents,
		Admission:          currentWaveAdmissionNotice(),
	}
}

func mountWaves(mux *http.ServeMux, waves *app.WaveService) {
	mux.HandleFunc("POST /v1/waves/preview", func(w http.ResponseWriter, r *http.Request) {
		handlePreviewWave(w, r, waves)
	})
	mux.HandleFunc("GET /v1/waves", func(w http.ResponseWriter, r *http.Request) {
		handleListWaves(w, r, waves)
	})
	mux.HandleFunc("POST /v1/waves", func(w http.ResponseWriter, r *http.Request) {
		handleCreateWave(w, r, waves)
	})
	mux.HandleFunc("GET /v1/waves/{id}", func(w http.ResponseWriter, r *http.Request) {
		handleGetWave(w, r, waves)
	})
	mux.HandleFunc("POST /v1/waves/{id}/versions", func(w http.ResponseWriter, r *http.Request) {
		handleReviseWave(w, r, waves)
	})
	mux.HandleFunc("POST /v1/waves/{id}/decisions", func(w http.ResponseWriter, r *http.Request) {
		handleDecideWave(w, r, waves)
	})
}

func handlePreviewWave(w http.ResponseWriter, r *http.Request, waves *app.WaveService) {
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown query parameter"))
		return
	}
	spec, ok := decodeWaveSpecJSON(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), waveEvalTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(waveEvalTimeout + 5*time.Second))

	preview, err := waves.Preview(ctx, spec)
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(wireWaveVersion(preview))
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, http.StatusOK, data)
}

func handleListWaves(w http.ResponseWriter, r *http.Request, waves *app.WaveService) {
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown query parameter"))
		return
	}
	items, err := waves.List(r.Context())
	if err != nil {
		publicError(w, err)
		return
	}
	if items == nil {
		items = []domain.Wave{}
	}
	data, err := json.Marshal(waveListDTO{Items: items})
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, http.StatusOK, data)
}

func handleCreateWave(w http.ResponseWriter, r *http.Request, waves *app.WaveService) {
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown query parameter"))
		return
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	spec, ok := decodeWaveSpecJSON(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), waveEvalTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(waveEvalTimeout + 5*time.Second))

	res, err := waves.Create(ctx, domain.RequestOwner, m.Key, r.Method, r.URL.Path, spec)
	if err != nil {
		publicError(w, err)
		return
	}
	body, err := wireWaveCreateReceiptJSON(res.Body)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, res.Status, body)
}

func parseStrictWaveDecimalInt64(raw string) (int64, bool) {
	if raw == "" {
		return 0, false
	}
	for i := range len(raw) {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

func parseWaveViewQuery(r *http.Request) (store.WaveViewQuery, error) {
	if r.URL.RawQuery == "" {
		return store.WaveViewQuery{}, nil
	}
	if strings.Contains(r.URL.RawQuery, ";") {
		return store.WaveViewQuery{}, domain.Invalid("invalid query parameter")
	}
	params, err := parseStrictQueryParams(r)
	if err != nil {
		return store.WaveViewQuery{}, domain.Invalid("invalid query parameter")
	}
	var q store.WaveViewQuery
	for name, values := range params {
		if len(values) != 1 {
			return store.WaveViewQuery{}, domain.Invalid("duplicate query parameter")
		}
		val, ok := parseStrictWaveDecimalInt64(values[0])
		if !ok {
			return store.WaveViewQuery{}, domain.Invalid("invalid " + name + " query parameter")
		}
		switch name {
		case "versions_after":
			q.VersionsAfter = val
		case "versions_limit":
			if val > store.MaxWaveVersionsLimit {
				return store.WaveViewQuery{}, domain.Invalid("versions_limit must be between 0 and 50")
			}
			q.VersionsLimit = int(val)
			q.HasVersionsLimit = true
		case "decisions_after":
			q.DecisionsAfter = val
		case "decisions_limit":
			if val > store.MaxWaveDecisionsLimit {
				return store.WaveViewQuery{}, domain.Invalid("decisions_limit must be between 0 and 100")
			}
			q.DecisionsLimit = int(val)
			q.HasDecisionsLimit = true
		case "events_after":
			q.EventsAfter = val
		case "events_limit":
			if val > store.MaxWaveEventsLimit {
				return store.WaveViewQuery{}, domain.Invalid("events_limit must be between 0 and 200")
			}
			q.EventsLimit = int(val)
			q.HasEventsLimit = true
		default:
			return store.WaveViewQuery{}, domain.Invalid("unknown query parameter")
		}
	}
	return store.NormalizeWaveViewQuery(q)
}

func handleGetWave(w http.ResponseWriter, r *http.Request, waves *app.WaveService) {
	q, err := parseWaveViewQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	waveID := r.PathValue("id")
	if !validNonNilUUID(waveID) {
		publicError(w, domain.Invalid("canonical wave UUID required"))
		return
	}
	view, err := waves.GetPage(r.Context(), waveID, q)
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(wireWaveView(view))
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, http.StatusOK, data)
}

func handleReviseWave(w http.ResponseWriter, r *http.Request, waves *app.WaveService) {
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown query parameter"))
		return
	}
	waveID := r.PathValue("id")
	if !validNonNilUUID(waveID) {
		publicError(w, domain.Invalid("canonical wave UUID required"))
		return
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	req, ok := decodeReviseWaveJSON(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), waveEvalTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(waveEvalTimeout + 5*time.Second))

	res, err := waves.Revise(ctx, domain.RequestOwner, waveID, m.Key, r.Method, r.URL.Path, req)
	if err != nil {
		publicError(w, err)
		return
	}
	body, err := wireWaveVersionJSON(res.Body)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, res.Status, body)
}

func handleDecideWave(w http.ResponseWriter, r *http.Request, waves *app.WaveService) {
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown query parameter"))
		return
	}
	waveID := r.PathValue("id")
	if !validNonNilUUID(waveID) {
		publicError(w, domain.Invalid("canonical wave UUID required"))
		return
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	in, ok := decodeDecideWaveJSON(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), waveEvalTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(waveEvalTimeout + 5*time.Second))

	res, err := waves.Decide(ctx, domain.RequestOwner, waveID, m.Key, r.Method, r.URL.Path, in)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, res.Status, res.Body)
}

func parseJSONHex4(b []byte) (uint16, bool) {
	if len(b) < 4 {
		return 0, false
	}
	var out uint16
	for i := range 4 {
		c := b[i]
		var digit uint16
		switch {
		case c >= '0' && c <= '9':
			digit = uint16(c - '0')
		case c >= 'a' && c <= 'f':
			digit = uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			digit = uint16(c-'A') + 10
		default:
			return 0, false
		}
		out = (out << 4) | digit
	}
	return out, true
}

// validateNoUnpairedJSONSurrogates rejects lone UTF-16 high/low surrogate
// escapes (\uD800..\uDFFF) in raw JSON string literals before Go's JSON
// decoder can silently coerce distinct unpaired escapes to U+FFFD.
func validateNoUnpairedJSONSurrogates(data []byte) error {
	for i := 0; i < len(data); i++ {
		if data[i] != '"' {
			continue
		}
		next, err := scanJSONStringSurrogates(data, i+1)
		if err != nil {
			return err
		}
		i = next
	}
	return nil
}

func scanJSONStringSurrogates(data []byte, i int) (int, error) {
	for i < len(data) {
		if data[i] == '"' {
			return i, nil
		}
		if data[i] != '\\' {
			i++
			continue
		}
		if i+1 >= len(data) {
			return 0, domain.Invalid("invalid JSON escape")
		}
		if data[i+1] != 'u' {
			i += 2
			continue
		}
		u1, ok := parseJSONHex4(data[i+2:])
		if !ok {
			return 0, domain.Invalid("invalid JSON unicode escape")
		}
		i += 6
		if u1 >= 0xDC00 && u1 <= 0xDFFF {
			return 0, domain.Invalid("unpaired JSON unicode surrogate")
		}
		if u1 >= 0xD800 && u1 <= 0xDBFF {
			if i+6 > len(data) || data[i] != '\\' || data[i+1] != 'u' {
				return 0, domain.Invalid("unpaired JSON unicode surrogate")
			}
			u2, ok := parseJSONHex4(data[i+2:])
			if !ok || u2 < 0xDC00 || u2 > 0xDFFF {
				return 0, domain.Invalid("unpaired JSON unicode surrogate")
			}
			i += 6
		}
	}
	return len(data), nil
}

func readWaveJSONBody(w http.ResponseWriter, r *http.Request) ([]byte, map[string]json.RawMessage, bool) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err != nil {
		Error(w, 413, "body_too_large", "request exceeds limit")
		return nil, nil, false
	}
	if !utf8.Valid(data) {
		publicError(w, domain.Invalid("JSON must be UTF-8"))
		return nil, nil, false
	}
	if err := validateNoUnpairedJSONSurrogates(data); err != nil {
		publicError(w, err)
		return nil, nil, false
	}
	fields, err := decodeObject(data)
	if err != nil {
		publicError(w, err)
		return nil, nil, false
	}
	return data, fields, true
}

func decodeWaveArray(raw json.RawMessage) ([]json.RawMessage, error) {
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil, domain.Invalid("JSON array required")
	}
	for _, elem := range arr {
		if bytes.Equal(bytes.TrimSpace(elem), []byte("null")) {
			return nil, domain.Invalid("null array element not allowed")
		}
	}
	return arr, nil
}

func validateWaveSpecFields(fields map[string]json.RawMessage, includeExpectedVersion bool) error {
	allowed := []string{"title", "epic_key", "projects", "items"}
	required := []string{"title", "projects", "items"}
	if includeExpectedVersion {
		allowed = append(allowed, "expected_version")
		required = append(required, "expected_version")
	}
	for name := range fields {
		if !slices.Contains(allowed, name) {
			return domain.Invalid("unknown JSON field")
		}
	}
	for _, req := range required {
		if _, ok := fields[req]; !ok {
			return domain.Invalid("required JSON field missing")
		}
	}
	if raw, ok := fields["epic_key"]; ok {
		var s string
		if json.Unmarshal(raw, &s) != nil || s == "" {
			return domain.Invalid("epic_key must not be empty")
		}
	}
	projElems, err := decodeWaveArray(fields["projects"])
	if err != nil {
		return err
	}
	for _, elem := range projElems {
		if err := validateWaveProjectObject(elem); err != nil {
			return err
		}
	}
	itemElems, err := decodeWaveArray(fields["items"])
	if err != nil {
		return err
	}
	for _, elem := range itemElems {
		if err := validateWaveItemObject(elem); err != nil {
			return err
		}
	}
	return nil
}

func validateWaveProjectObject(raw json.RawMessage) error {
	fields, err := decodeObject(raw)
	if err != nil {
		return err
	}
	allowed := []string{
		"key",
		"project_id",
		"name",
		"root_path",
		"description",
		"review_mode",
		"expected_head",
		"expected_repo_common_dir",
		"expected_object_format",
		"coordinator",
		"developer",
		"review",
		"research",
		"delivery_checks",
		"max_concurrent_requests",
	}
	for name := range fields {
		if !slices.Contains(allowed, name) {
			return domain.Invalid("unknown JSON field in project")
		}
	}
	if _, ok := fields["key"]; !ok {
		return domain.Invalid("wave project requires key")
	}
	for _, nonEmpty := range []string{"key", "project_id", "name", "root_path", "expected_head", "expected_repo_common_dir", "expected_object_format"} {
		if v, present := fields[nonEmpty]; present {
			var s string
			if json.Unmarshal(v, &s) != nil || s == "" {
				return domain.Invalid(nonEmpty + " must not be empty")
			}
		}
	}
	if v, present := fields["max_concurrent_requests"]; present {
		var limit int
		if json.Unmarshal(v, &limit) != nil || limit < 1 || limit > domain.MaxProjectConcurrentRequests {
			return domain.Invalid("max_concurrent_requests must be between 1 and 8")
		}
	}
	versionPresent, err := validateAttachNestedProfiles(fields)
	if err != nil {
		return err
	}
	for _, role := range []string{"coordinator", "developer", "review", "research", "delivery_checks"} {
		if !versionPresent[role] {
			continue
		}
		var sel app.AttachProfileSelection
		if json.Unmarshal(fields[role], &sel) != nil || sel.Version == "" {
			return domain.Invalid(role + " profile version must not be empty")
		}
	}
	return nil
}

func validateWaveItemObject(raw json.RawMessage) error {
	fields, err := decodeObject(raw)
	if err != nil {
		return err
	}
	allowed := []string{
		"key",
		"project_key",
		"goal",
		"epic_key",
		"expected_base_revision",
		"review_required",
		"depends_on",
		"merge_conditions",
	}
	for name := range fields {
		if !slices.Contains(allowed, name) {
			return domain.Invalid("unknown JSON field in item")
		}
	}
	for _, req := range []string{"key", "project_key", "goal"} {
		if _, ok := fields[req]; !ok {
			return domain.Invalid("required item field missing")
		}
	}
	for _, nonEmpty := range []string{"key", "project_key", "epic_key", "expected_base_revision"} {
		if v, present := fields[nonEmpty]; present {
			var s string
			if json.Unmarshal(v, &s) != nil || s == "" {
				return domain.Invalid(nonEmpty + " must not be empty")
			}
		}
	}
	if rawDeps, present := fields["depends_on"]; present {
		if _, err := decodeWaveArray(rawDeps); err != nil {
			return err
		}
	}
	if rawConds, present := fields["merge_conditions"]; present {
		condElems, err := decodeWaveArray(rawConds)
		if err != nil {
			return err
		}
		for _, elem := range condElems {
			if err := validateWaveMergeConditionObject(elem); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateWaveMergeConditionObject(raw json.RawMessage) error {
	fields, err := decodeObject(raw)
	if err != nil {
		return err
	}
	allowed := []string{"target_branch", "required_revisions", "required_item_keys"}
	for name := range fields {
		if !slices.Contains(allowed, name) {
			return domain.Invalid("unknown JSON field in merge_condition")
		}
	}
	if _, ok := fields["target_branch"]; !ok {
		return domain.Invalid("merge_condition requires target_branch")
	}
	if rawRevs, ok := fields["required_revisions"]; ok {
		if _, err := decodeWaveArray(rawRevs); err != nil {
			return err
		}
	}
	if rawKeys, ok := fields["required_item_keys"]; ok {
		if _, err := decodeWaveArray(rawKeys); err != nil {
			return err
		}
	}
	return nil
}

func decodeWaveSpecJSON(w http.ResponseWriter, r *http.Request) (app.WaveSpecInput, bool) {
	data, fields, ok := readWaveJSONBody(w, r)
	if !ok {
		return app.WaveSpecInput{}, false
	}
	if err := validateWaveSpecFields(fields, false); err != nil {
		publicError(w, err)
		return app.WaveSpecInput{}, false
	}
	var out app.WaveSpecInput
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		publicError(w, domain.Invalid("invalid field type"))
		return app.WaveSpecInput{}, false
	}
	return out, true
}

func decodeReviseWaveJSON(w http.ResponseWriter, r *http.Request) (app.ReviseWaveRequest, bool) {
	data, fields, ok := readWaveJSONBody(w, r)
	if !ok {
		return app.ReviseWaveRequest{}, false
	}
	if err := validateWaveSpecFields(fields, true); err != nil {
		publicError(w, err)
		return app.ReviseWaveRequest{}, false
	}
	var out app.ReviseWaveRequest
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		publicError(w, domain.Invalid("invalid field type"))
		return app.ReviseWaveRequest{}, false
	}
	return out, true
}

func decodeDecideWaveJSON(w http.ResponseWriter, r *http.Request) (store.DecideWaveInput, bool) {
	data, fields, ok := readWaveJSONBody(w, r)
	if !ok {
		return store.DecideWaveInput{}, false
	}
	allowed := []string{"expected_version", "expected_digest", "decision", "comment"}
	for name := range fields {
		if !slices.Contains(allowed, name) {
			publicError(w, domain.Invalid("unknown JSON field"))
			return store.DecideWaveInput{}, false
		}
	}
	for _, req := range []string{"expected_version", "expected_digest", "decision"} {
		if _, exists := fields[req]; !exists {
			publicError(w, domain.Invalid("required JSON field missing"))
			return store.DecideWaveInput{}, false
		}
	}
	var expectedDigest string
	if json.Unmarshal(fields["expected_digest"], &expectedDigest) != nil || expectedDigest == "" {
		publicError(w, domain.Invalid("expected_digest must not be empty"))
		return store.DecideWaveInput{}, false
	}
	var out store.DecideWaveInput
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		publicError(w, domain.Invalid("invalid field type"))
		return store.DecideWaveInput{}, false
	}
	return out, true
}
