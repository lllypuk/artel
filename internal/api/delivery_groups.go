package api

import (
	"context"
	"encoding/json"
	"errors"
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

type prepareUnitDTO struct {
	ExpectedVersion  int64  `json:"expected_version"`
	ResolvedRevision string `json:"resolved_revision,omitempty"`
}

type verifyUnitDTO struct {
	ExpectedVersion int64 `json:"expected_version"`
}

type deliverGroupDTO struct {
	Action domain.DeliveryAction `json:"action"`
}

type deliverUnitDTO struct {
	Action            domain.DeliveryAction `json:"action"`
	BaseRevision      string                `json:"base_revision"`
	AssembledRevision string                `json:"assembled_revision"`
}

// WithDeliveryGroups configures the DeliveryGroupService used by the HTTP API.
// Production arteld leaves the external target, inspector, and verification
// runners nil (local-only pilot mode); tests may inject test-only recipients
// or runners to verify the real HTTP/CLI pipeline end-to-end.
func WithDeliveryGroups(svc *app.DeliveryGroupService) Option {
	return func(c *serverConfig) {
		c.deliveryGroups = svc
	}
}

func mountDeliveryGroups(mux *http.ServeMux, s *store.Store, svc *app.DeliveryGroupService) {
	mux.HandleFunc("GET /v1/projects/{id}/delivery-grouping-policy", func(w http.ResponseWriter, r *http.Request) {
		handleGetProjectDeliveryGroupingPolicy(w, r, s)
	})
	mux.HandleFunc("PUT /v1/projects/{id}/delivery-grouping-policy", func(w http.ResponseWriter, r *http.Request) {
		handlePutProjectDeliveryGroupingPolicy(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/projects/{project}/delivery-groups", func(w http.ResponseWriter, r *http.Request) {
		handleListDeliveryGroups(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/projects/{project}/delivery-groups", func(w http.ResponseWriter, r *http.Request) {
		handleCreateDeliveryGroup(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/delivery-groups/{group}", func(w http.ResponseWriter, r *http.Request) {
		handleGetDeliveryGroup(w, r, svc)
	})
	mux.HandleFunc("GET /acp/v1/delivery-groups/{group}/git", func(w http.ResponseWriter, r *http.Request) {
		handleGetDeliveryGroupGit(w, r, svc)
	})
	mux.HandleFunc("GET /acp/v1/delivery-groups/{group}/decision-packet", func(w http.ResponseWriter, r *http.Request) {
		handleGetDeliveryGroupDecisionPacket(w, r, svc)
	})
	mux.HandleFunc("POST /acp/v1/delivery-groups/{group}/decision", func(w http.ResponseWriter, r *http.Request) {
		handleRecordDeliveryGroupDecision(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/delivery-groups/{group}/decision/import", func(w http.ResponseWriter, r *http.Request) {
		handleImportDeliveryGroupDecision(w, r, svc)
	})
	mux.HandleFunc("POST /acp/v1/delivery-groups/{group}/prepare", func(w http.ResponseWriter, r *http.Request) {
		handlePrepareDeliveryGroup(w, r, svc)
	})
	mux.HandleFunc("POST /acp/v1/delivery-groups/{group}/deliveries", func(w http.ResponseWriter, r *http.Request) {
		handleDeliverDeliveryGroup(w, r, svc)
	})
	mux.HandleFunc("POST /acp/v1/delivery-groups/{group}/reconcile", func(w http.ResponseWriter, r *http.Request) {
		handleReconcileDeliveryGroup(w, r, svc)
	})
	mux.HandleFunc("GET /acp/v1/delivery-groups/{group}/units/{unit}", func(w http.ResponseWriter, r *http.Request) {
		handleGetDeliveryUnit(w, r, svc)
	})
	mux.HandleFunc("POST /acp/v1/delivery-groups/{group}/units/{unit}/prepare", func(w http.ResponseWriter, r *http.Request) {
		handlePrepareDeliveryUnit(w, r, svc)
	})
	mux.HandleFunc("POST /acp/v1/delivery-groups/{group}/units/{unit}/verify", func(w http.ResponseWriter, r *http.Request) {
		handleVerifyDeliveryUnit(w, r, svc)
	})
	mux.HandleFunc("POST /acp/v1/delivery-groups/{group}/units/{unit}/deliveries", func(w http.ResponseWriter, r *http.Request) {
		handleDeliverDeliveryUnit(w, r, svc)
	})
	mux.HandleFunc("GET /acp/v1/delivery-groups/{group}/units/{unit}/deliveries/{delivery}", func(w http.ResponseWriter, r *http.Request) {
		handleGetDeliveryUnitDelivery(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/delivery-groups/{group}/units/{unit}/deliveries/{delivery}/resolve", func(w http.ResponseWriter, r *http.Request) {
		handleResolveDeliveryUnitDelivery(w, r, s)
	})
}

func requireDeliveryGroupOwner(r *http.Request) error {
	if err := requireRequestOwner(r); err != nil {
		return err
	}
	if len(r.Header.Values("X-Artel-Claim")) != 0 {
		return &domain.Error{Code: "unauthorized", Message: "owner credential required"}
	}
	return nil
}

func requireDeliveryGroupOwnerNoQuery(w http.ResponseWriter, r *http.Request) bool {
	if err := requireDeliveryGroupOwner(r); err != nil {
		publicError(w, err)
		return false
	}
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown request query"))
		return false
	}
	return true
}

func requireDeliveryGroupOwnerMutation(w http.ResponseWriter, r *http.Request) (store.Mutation, bool) {
	if !requireDeliveryGroupOwnerNoQuery(w, r) {
		return store.Mutation{}, false
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return store.Mutation{}, false
	}
	return m, true
}

type nestedArrayObjectSchema struct {
	field    string
	allowed  []string
	required []string
}

func decodeStrictDeliveryJSON(w http.ResponseWriter, r *http.Request, target any, allowed, required []string, nested ...nestedArrayObjectSchema) bool {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err != nil {
		Error(w, 413, "body_too_large", "request exceeds limit")
		return false
	}
	if !utf8.Valid(data) {
		publicError(w, domain.Invalid("JSON must be UTF-8"))
		return false
	}
	fields, err := decodeObject(data)
	if err != nil {
		publicError(w, err)
		return false
	}
	for name := range fields {
		if !slices.Contains(allowed, name) {
			publicError(w, domain.Invalid("unknown JSON field"))
			return false
		}
	}
	for _, name := range required {
		if _, ok := fields[name]; !ok {
			publicError(w, domain.Invalid("required JSON field missing"))
			return false
		}
	}
	for _, schema := range nested {
		raw, ok := fields[schema.field]
		if !ok {
			continue
		}
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			publicError(w, domain.Invalid("invalid field type"))
			return false
		}
		for _, item := range items {
			obj, err := decodeObject(item)
			if err != nil {
				publicError(w, err)
				return false
			}
			for name := range obj {
				if !slices.Contains(schema.allowed, name) {
					publicError(w, domain.Invalid("unknown JSON field"))
					return false
				}
			}
			for _, name := range schema.required {
				if _, ok := obj[name]; !ok {
					publicError(w, domain.Invalid("required JSON field missing"))
					return false
				}
			}
		}
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		publicError(w, domain.Invalid("invalid field type"))
		return false
	}
	return true
}

func handleGetProjectDeliveryGroupingPolicy(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown query parameter"))
		return
	}
	projectID := r.PathValue("id")
	if !validCanonicalNonNilUUID(projectID) {
		publicError(w, domain.Invalid("canonical project UUID required"))
		return
	}
	policy, err := s.ProjectDeliveryGroupingPolicy(r.Context(), projectID)
	sendJSONValue(w, policy, err)
}

func handlePutProjectDeliveryGroupingPolicy(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown query parameter"))
		return
	}
	projectID := r.PathValue("id")
	if !validCanonicalNonNilUUID(projectID) {
		publicError(w, domain.Invalid("canonical project UUID required"))
		return
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	var in store.SetProjectDeliveryGroupingPolicyInput
	allowed := []string{"expected_version", "default_mode", "allowed_modes"}
	if !decodeStrictDeliveryJSON(w, r, &in, allowed, allowed) {
		return
	}
	in.Actor = domain.RequestOwner
	res, err := s.SetProjectDeliveryGroupingPolicy(r.Context(), projectID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleListDeliveryGroups(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if err := requireDeliveryGroupOwner(r); err != nil {
		publicError(w, err)
		return
	}
	projectID := r.PathValue("project")
	if !validCanonicalNonNilUUID(projectID) {
		publicError(w, domain.Invalid("canonical project UUID required"))
		return
	}
	params, err := parseStrictQueryParams(r)
	if err != nil {
		publicError(w, err)
		return
	}
	var after int64
	var limit int
	for name, values := range params {
		switch name {
		case "after":
			after, err = parseCanonicalNonNegInt64(values[0])
		case "limit":
			limit, err = strconv.Atoi(values[0])
			if err == nil && (limit < 1 || limit > 100 || strconv.Itoa(limit) != values[0]) {
				err = domain.Invalid("invalid delivery group page limit")
			}
		default:
			err = domain.Invalid("unknown request query")
		}
		if err != nil {
			publicError(w, domain.Invalid("invalid delivery group query"))
			return
		}
	}
	page, err := s.ListDeliveryGroups(r.Context(), projectID, after, limit)
	sendJSONValue(w, page, err)
}

func handleCreateDeliveryGroup(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	projectID := r.PathValue("project")
	if !validCanonicalNonNilUUID(projectID) {
		publicError(w, domain.Invalid("canonical project UUID required"))
		return
	}
	var in store.CreateDeliveryGroupInput
	allowed := []string{"selection_kind", "goal_id", "goal", "requested_mode", "target_branch", "members"}
	required := []string{"selection_kind"}
	memberSchema := nestedArrayObjectSchema{
		field:    "members",
		allowed:  []string{"request_id", "depends_on"},
		required: []string{"request_id"},
	}
	if !decodeStrictDeliveryJSON(w, r, &in, allowed, required, memberSchema) {
		return
	}
	in.Actor = domain.RequestOwner
	in.ProjectID = projectID
	res, err := s.CreateDeliveryGroup(r.Context(), m.Key, in)
	sendStoreResult(w, res, err)
}

func handleGetDeliveryGroup(w http.ResponseWriter, r *http.Request, svc *app.DeliveryGroupService) {
	if !requireDeliveryGroupOwnerNoQuery(w, r) {
		return
	}
	groupID := r.PathValue("group")
	if !validCanonicalNonNilUUID(groupID) {
		publicError(w, domain.Invalid("canonical group UUID required"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))

	detail, err := svc.ShowGroup(ctx, domain.RequestOwner, groupID)
	sendJSONValue(w, detail, err)
}

func handleGetDeliveryGroupGit(w http.ResponseWriter, r *http.Request, svc *app.DeliveryGroupService) {
	if !requireDeliveryGroupOwnerNoQuery(w, r) {
		return
	}
	groupID := r.PathValue("group")
	if !validCanonicalNonNilUUID(groupID) {
		publicError(w, domain.Invalid("canonical group UUID required"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))

	insp, err := svc.InspectGroupGit(ctx, domain.RequestOwner, groupID)
	sendJSONValue(w, insp, err)
}

func handleGetDeliveryGroupDecisionPacket(w http.ResponseWriter, r *http.Request, svc *app.DeliveryGroupService) {
	if !requireDeliveryGroupOwnerNoQuery(w, r) {
		return
	}
	groupID := r.PathValue("group")
	if !validCanonicalNonNilUUID(groupID) {
		publicError(w, domain.Invalid("canonical group UUID required"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))

	packet, err := svc.BuildDecisionPacket(ctx, domain.RequestOwner, groupID)
	sendJSONValue(w, packet, err)
}

func handleRecordDeliveryGroupDecision(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	groupID := r.PathValue("group")
	if !validCanonicalNonNilUUID(groupID) {
		publicError(w, domain.Invalid("canonical group UUID required"))
		return
	}
	var in store.RecordDeliveryGroupDecisionInput
	allowed := []string{"expected_version", "decided_by", "strategy", "explanation", "units"}
	required := []string{"expected_version", "decided_by", "strategy", "explanation"}
	unitSchema := nestedArrayObjectSchema{
		field:    "units",
		allowed:  []string{"unit_key", "request_ids"},
		required: []string{"request_ids"},
	}
	if !decodeStrictDeliveryJSON(w, r, &in, allowed, required, unitSchema) {
		return
	}
	if in.DecidedBy != domain.DeliveryDecisionSourceOwner {
		publicError(w, domain.Invalid("agent decisions must be imported from a verified decision packet via /decision/import"))
		return
	}
	in.Actor = domain.RequestOwner
	res, err := s.RecordDeliveryGroupDecision(r.Context(), groupID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleImportDeliveryGroupDecision(w http.ResponseWriter, r *http.Request, svc *app.DeliveryGroupService) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	groupID := r.PathValue("group")
	if !validCanonicalNonNilUUID(groupID) {
		publicError(w, domain.Invalid("canonical group UUID required"))
		return
	}
	var resp domain.DeliveryGroupDecisionResponse
	allowed := []string{"schema_version", "group_id", "group_version", "grouping_policy_version", "packet_digest", "agent_label", "strategy", "explanation", "units"}
	required := []string{"schema_version", "group_id", "group_version", "grouping_policy_version", "packet_digest", "agent_label", "strategy", "explanation"}
	unitSchema := nestedArrayObjectSchema{
		field:    "units",
		allowed:  []string{"unit_key", "request_ids"},
		required: []string{"request_ids"},
	}
	if !decodeStrictDeliveryJSON(w, r, &resp, allowed, required, unitSchema) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))

	updated, err := svc.ImportAgentDecision(ctx, app.ImportDeliveryGroupDecisionInput{
		Actor:          domain.RequestOwner,
		GroupID:        groupID,
		IdempotencyKey: m.Key,
		Response:       resp,
	})
	sendJSONValue(w, updated, err)
}

func handlePrepareDeliveryGroup(w http.ResponseWriter, r *http.Request, svc *app.DeliveryGroupService) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	groupID := r.PathValue("group")
	if !validCanonicalNonNilUUID(groupID) {
		publicError(w, domain.Invalid("canonical group UUID required"))
		return
	}
	var empty struct{}
	if !decodeStrictDeliveryJSON(w, r, &empty, nil, nil) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))

	report, err := svc.PrepareGroup(ctx, app.PrepareDeliveryGroupInput{
		Actor:          domain.RequestOwner,
		GroupID:        groupID,
		IdempotencyKey: m.Key,
	})
	sendJSONValue(w, report, err)
}

func handleGetDeliveryUnit(w http.ResponseWriter, r *http.Request, svc *app.DeliveryGroupService) {
	if !requireDeliveryGroupOwnerNoQuery(w, r) {
		return
	}
	groupID := r.PathValue("group")
	unitID := r.PathValue("unit")
	if !validCanonicalNonNilUUID(groupID) || !validCanonicalNonNilUUID(unitID) {
		publicError(w, domain.Invalid("canonical group and unit UUIDs required"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))

	detail, err := svc.ShowUnit(ctx, domain.RequestOwner, groupID, unitID)
	sendJSONValue(w, detail, err)
}

func handlePrepareDeliveryUnit(w http.ResponseWriter, r *http.Request, svc *app.DeliveryGroupService) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	groupID := r.PathValue("group")
	unitID := r.PathValue("unit")
	if !validCanonicalNonNilUUID(groupID) || !validCanonicalNonNilUUID(unitID) {
		publicError(w, domain.Invalid("canonical group and unit UUIDs required"))
		return
	}
	var dto prepareUnitDTO
	if !decodeStrictDeliveryJSON(w, r, &dto, []string{"expected_version", "resolved_revision"}, []string{"expected_version"}) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))

	updated, err := svc.PrepareUnit(ctx, app.PrepareDeliveryUnitInput{
		Actor:            domain.RequestOwner,
		GroupID:          groupID,
		UnitID:           unitID,
		IdempotencyKey:   m.Key,
		ExpectedVersion:  dto.ExpectedVersion,
		ResolvedRevision: dto.ResolvedRevision,
	})
	sendJSONValue(w, updated, err)
}

func handleVerifyDeliveryUnit(w http.ResponseWriter, r *http.Request, svc *app.DeliveryGroupService) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	groupID := r.PathValue("group")
	unitID := r.PathValue("unit")
	if !validCanonicalNonNilUUID(groupID) || !validCanonicalNonNilUUID(unitID) {
		publicError(w, domain.Invalid("canonical group and unit UUIDs required"))
		return
	}
	var dto verifyUnitDTO
	// Strictly accept ONLY expected_version; never accept client-supplied check or review success flags.
	if !decodeStrictDeliveryJSON(w, r, &dto, []string{"expected_version"}, []string{"expected_version"}) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.DeliveryGroupVerifyTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.DeliveryGroupVerifyTimeout + 5*time.Second))

	updated, err := svc.VerifyUnit(ctx, app.VerifyDeliveryUnitInput{
		Actor:           domain.RequestOwner,
		GroupID:         groupID,
		UnitID:          unitID,
		IdempotencyKey:  m.Key,
		ExpectedVersion: dto.ExpectedVersion,
	})
	sendJSONValue(w, updated, err)
}

func handleDeliverDeliveryGroup(w http.ResponseWriter, r *http.Request, svc *app.DeliveryGroupService) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	groupID := r.PathValue("group")
	if !validCanonicalNonNilUUID(groupID) {
		publicError(w, domain.Invalid("canonical group UUID required"))
		return
	}
	var dto deliverGroupDTO
	if !decodeStrictDeliveryJSON(w, r, &dto, []string{"action"}, []string{"action"}) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))

	report, err := svc.DeliverGroup(ctx, app.DeliverDeliveryGroupInput{
		Actor:          domain.RequestOwner,
		GroupID:        groupID,
		IdempotencyKey: m.Key,
		Action:         dto.Action,
	})
	if err != nil {
		var uncertain *app.DeliveryUnitUncertainError
		if errors.As(err, &uncertain) {
			// If a live attempt transitioned to unknown in this call, return the durable report
			// (HTTP 200) matching DeliverUnitResult semantics; if blocked by an existing unknown
			// fence before dispatch, return HTTP 409 conflict.
			if len(report.Units) > 0 && report.Units[len(report.Units)-1].ErrorCode == "unknown" {
				sendJSONValue(w, report, nil)
				return
			}
			publicError(w, domain.Conflict(uncertain.Error()))
			return
		}
		publicError(w, err)
		return
	}
	sendJSONValue(w, report, nil)
}

func handleDeliverDeliveryUnit(w http.ResponseWriter, r *http.Request, svc *app.DeliveryGroupService) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	groupID := r.PathValue("group")
	unitID := r.PathValue("unit")
	if !validCanonicalNonNilUUID(groupID) || !validCanonicalNonNilUUID(unitID) {
		publicError(w, domain.Invalid("canonical group and unit UUIDs required"))
		return
	}
	var dto deliverUnitDTO
	fields := []string{"action", "base_revision", "assembled_revision"}
	if !decodeStrictDeliveryJSON(w, r, &dto, fields, fields) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))

	res, err := svc.DeliverUnitResult(ctx, app.DeliverDeliveryUnitInput{
		Actor:             domain.RequestOwner,
		GroupID:           groupID,
		UnitID:            unitID,
		IdempotencyKey:    m.Key,
		Action:            dto.Action,
		BaseRevision:      dto.BaseRevision,
		AssembledRevision: dto.AssembledRevision,
	})
	sendStoreResult(w, res, err)
}

func handleGetDeliveryUnitDelivery(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if !requireDeliveryGroupOwnerNoQuery(w, r) {
		return
	}
	groupID := r.PathValue("group")
	unitID := r.PathValue("unit")
	deliveryID := r.PathValue("delivery")
	if !validCanonicalNonNilUUID(groupID) || !validCanonicalNonNilUUID(unitID) || !validCanonicalNonNilUUID(deliveryID) {
		publicError(w, domain.Invalid("canonical group, unit, and delivery UUIDs required"))
		return
	}
	detail, err := s.DeliveryUnitDeliveryDetail(r.Context(), groupID, unitID, deliveryID)
	sendJSONValue(w, detail, err)
}

func handleResolveDeliveryUnitDelivery(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	groupID := r.PathValue("group")
	unitID := r.PathValue("unit")
	deliveryID := r.PathValue("delivery")
	if !validCanonicalNonNilUUID(groupID) || !validCanonicalNonNilUUID(unitID) || !validCanonicalNonNilUUID(deliveryID) {
		publicError(w, domain.Invalid("canonical group, unit, and delivery UUIDs required"))
		return
	}
	var in store.ResolveDeliveryUnitDeliveryInput
	allowed := []string{"expected_version", "resolution", "reason", "external_ref"}
	required := []string{"expected_version", "resolution", "reason"}
	if !decodeStrictDeliveryJSON(w, r, &in, allowed, required) {
		return
	}
	in.Actor = domain.RequestOwner
	res, err := s.ResolveDeliveryUnitDelivery(r.Context(), groupID, unitID, deliveryID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleReconcileDeliveryGroup(w http.ResponseWriter, r *http.Request, svc *app.DeliveryGroupService) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	groupID := r.PathValue("group")
	if !validCanonicalNonNilUUID(groupID) {
		publicError(w, domain.Invalid("canonical group UUID required"))
		return
	}
	var empty struct{}
	if !decodeStrictDeliveryJSON(w, r, &empty, nil, nil) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))

	report, err := svc.ReconcileGroup(ctx, app.ReconcileDeliveryGroupInput{
		Actor:          domain.RequestOwner,
		GroupID:        groupID,
		IdempotencyKey: m.Key,
	})
	if err != nil {
		var uncertain *app.DeliveryUnitUncertainError
		if errors.As(err, &uncertain) {
			sendJSONValue(w, report, nil)
			return
		}
		publicError(w, err)
		return
	}
	sendJSONValue(w, report, nil)
}
