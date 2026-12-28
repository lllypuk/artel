package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// WithMergeTrain configures the MergeTrainService used by the HTTP API.
// Production arteld leaves the external target nil (local-only mode); tests may
// inject a test-only atomic CAS recipient to exercise the full pipeline.
func WithMergeTrain(svc *app.MergeTrainService) Option {
	return func(c *serverConfig) {
		c.mergeTrain = svc
	}
}

func mountMergeTrain(mux *http.ServeMux, svc *app.MergeTrainService) {
	mux.HandleFunc("GET /v1/merge-train", func(w http.ResponseWriter, r *http.Request) {
		handleListAllMergeTrain(w, r, svc)
	})
	mux.HandleFunc("GET /acp/v1/projects/{project}/merge-train", func(w http.ResponseWriter, r *http.Request) {
		handleListProjectMergeTrain(w, r, svc)
	})
	mux.HandleFunc("POST /acp/v1/projects/{project}/merge-train/items", func(w http.ResponseWriter, r *http.Request) {
		handleEnqueueMergeTrain(w, r, svc)
	})
	mux.HandleFunc("GET /acp/v1/merge-train/items/{item}", func(w http.ResponseWriter, r *http.Request) {
		handleShowMergeTrainItem(w, r, svc)
	})
	mux.HandleFunc("POST /acp/v1/merge-train/items/{item}/attach-fix", func(w http.ResponseWriter, r *http.Request) {
		handleAttachMergeTrainFix(w, r, svc)
	})
	mux.HandleFunc("POST /acp/v1/merge-train/items/{item}/decide", func(w http.ResponseWriter, r *http.Request) {
		handleDecideMergeTrainItem(w, r, svc)
	})
	mux.HandleFunc("POST /acp/v1/merge-train/items/{item}/approval", func(w http.ResponseWriter, r *http.Request) {
		handleBumpMergeTrainApproval(w, r, svc)
	})
	mux.HandleFunc("POST /acp/v1/merge-train/items/{item}/reconcile", func(w http.ResponseWriter, r *http.Request) {
		handleReconcileMergeTrainItem(w, r, svc)
	})
	mux.HandleFunc("POST /acp/v1/merge-train/items/{item}/intents/{intent}/resolve", func(w http.ResponseWriter, r *http.Request) {
		handleResolveMergeTrainIntent(w, r, svc)
	})
	mux.HandleFunc("POST /acp/v1/merge-train/items/{item}/cancel", func(w http.ResponseWriter, r *http.Request) {
		handleCancelMergeTrainItem(w, r, svc)
	})
}

func parseMergeTrainQueryValues(params url.Values, allowProject bool) (store.MergeTrainQueueQuery, error) {
	var q store.MergeTrainQueueQuery
	for k, vals := range params {
		if len(vals) != 1 || vals[0] == "" {
			return store.MergeTrainQueueQuery{}, domain.Invalid("invalid query parameter")
		}
		switch k {
		case "project_id":
			if !allowProject || !validUUID(vals[0]) {
				return store.MergeTrainQueueQuery{}, domain.Invalid("invalid project_id query parameter")
			}
			q.ProjectID = vals[0]
		case "target_branch":
			if !domain.ValidDeliveryBranchName(vals[0]) {
				return store.MergeTrainQueueQuery{}, domain.Invalid("invalid target_branch query parameter")
			}
			q.TargetBranch = vals[0]
		default:
			return store.MergeTrainQueueQuery{}, domain.Invalid("unknown merge train query parameter")
		}
	}
	return q, nil
}

func handleListAllMergeTrain(w http.ResponseWriter, r *http.Request, svc *app.MergeTrainService) {
	params, err := requireKanbanOwnerQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	q, err := parseMergeTrainQueryValues(params, true)
	if err != nil {
		publicError(w, err)
		return
	}
	view, err := svc.ListQueue(r.Context(), domain.RequestOwner, q)
	sendJSONValue(w, view, err)
}

func handleListProjectMergeTrain(w http.ResponseWriter, r *http.Request, svc *app.MergeTrainService) {
	if err := requireDeliveryGroupOwner(r); err != nil {
		publicError(w, err)
		return
	}
	if strings.Contains(r.URL.RawQuery, ";") {
		publicError(w, domain.Invalid("invalid merge train query"))
		return
	}
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		publicError(w, domain.Invalid("invalid merge train query"))
		return
	}
	q, err := parseMergeTrainQueryValues(params, false)
	if err != nil {
		publicError(w, err)
		return
	}
	projectID := r.PathValue("project")
	if !validUUID(projectID) {
		publicError(w, domain.Invalid("canonical project UUID required"))
		return
	}
	q.ProjectID = projectID
	view, err := svc.ListQueue(r.Context(), domain.RequestOwner, q)
	sendJSONValue(w, view, err)
}

type enqueueMergeTrainDTO struct {
	RequestID             json.RawMessage `json:"request_id"`
	DeliveryGroupID       json.RawMessage `json:"delivery_group_id"`
	TargetBranch          json.RawMessage `json:"target_branch"`
	DependsOn             json.RawMessage `json:"depends_on"`
	PlanFinalCheckProfile json.RawMessage `json:"plan_final_check_profile"`
	ApprovalVersion       json.RawMessage `json:"approval_version"`
}

type parsedEnqueueMergeTrain struct {
	requestID             string
	deliveryGroupID       string
	hasTargetBranch       bool
	targetBranch          string
	hasDependsOn          bool
	dependsOn             []string
	planFinalCheckProfile string
	approvalVersion       int64
}

func isRawJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func decodeNonNullString(raw json.RawMessage, field string) (string, error) {
	if isRawJSONNull(raw) {
		return "", domain.Invalid(field + " must be a string")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", domain.Invalid(field + " must be a string")
	}
	return s, nil
}

func parseEnqueueMergeTrainDTO(dto enqueueMergeTrainDTO) (parsedEnqueueMergeTrain, error) {
	var out parsedEnqueueMergeTrain
	if len(dto.RequestID) > 0 {
		s, err := decodeNonNullString(dto.RequestID, "request_id")
		if err != nil {
			return out, err
		}
		out.requestID = s
	}
	if len(dto.DeliveryGroupID) > 0 {
		s, err := decodeNonNullString(dto.DeliveryGroupID, "delivery_group_id")
		if err != nil {
			return out, err
		}
		out.deliveryGroupID = s
	}
	if (len(dto.RequestID) > 0) == (len(dto.DeliveryGroupID) > 0) || (out.requestID == "") == (out.deliveryGroupID == "") {
		return out, domain.Invalid("specify exactly one of request_id or delivery_group_id")
	}
	if len(dto.TargetBranch) > 0 {
		s, err := decodeNonNullString(dto.TargetBranch, "target_branch")
		if err != nil {
			return out, err
		}
		out.hasTargetBranch = true
		out.targetBranch = s
	}
	if len(dto.DependsOn) > 0 {
		if isRawJSONNull(dto.DependsOn) {
			return out, domain.Invalid("depends_on must be an array of UUIDs")
		}
		var deps []string
		if err := json.Unmarshal(dto.DependsOn, &deps); err != nil {
			return out, domain.Invalid("depends_on must be an array of UUIDs")
		}
		out.hasDependsOn = true
		out.dependsOn = deps
	}
	if len(dto.PlanFinalCheckProfile) > 0 {
		s, err := decodeNonNullString(dto.PlanFinalCheckProfile, "plan_final_check_profile")
		if err != nil {
			return out, err
		}
		out.planFinalCheckProfile = s
	}
	if len(dto.ApprovalVersion) > 0 {
		if isRawJSONNull(dto.ApprovalVersion) {
			return out, domain.Invalid("approval_version must be an integer >= 1")
		}
		var ver int64
		if err := json.Unmarshal(dto.ApprovalVersion, &ver); err != nil {
			return out, domain.Invalid("approval_version must be an integer >= 1")
		}
		if ver < 1 {
			return out, domain.Invalid("approval_version must be >= 1")
		}
		out.approvalVersion = ver
	}
	return out, nil
}

func handleEnqueueMergeTrain(w http.ResponseWriter, r *http.Request, svc *app.MergeTrainService) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	projectID := r.PathValue("project")
	if !validUUID(projectID) {
		publicError(w, domain.Invalid("canonical project UUID required"))
		return
	}
	var dto enqueueMergeTrainDTO
	allowed := []string{"request_id", "delivery_group_id", "target_branch", "depends_on", "plan_final_check_profile", "approval_version"}
	if !decodeStrictDeliveryJSON(w, r, &dto, allowed, nil) {
		return
	}
	parsed, parseErr := parseEnqueueMergeTrainDTO(dto)
	if parseErr != nil {
		publicError(w, parseErr)
		return
	}
	var (
		res store.Result
		err error
	)
	if parsed.deliveryGroupID != "" {
		if parsed.hasDependsOn || parsed.hasTargetBranch {
			publicError(w, domain.Invalid("target_branch and depends_on are taken from delivery_group_id"))
			return
		}
		res, err = svc.EnqueueGroup(r.Context(), m.Key, store.EnqueueMergeTrainGroupInput{
			Actor:                 domain.RequestOwner,
			ProjectID:             projectID,
			GroupID:               parsed.deliveryGroupID,
			PlanFinalCheckProfile: parsed.planFinalCheckProfile,
			ApprovalVersion:       parsed.approvalVersion,
		})
	} else {
		if parsed.hasTargetBranch && strings.TrimSpace(parsed.targetBranch) == "" {
			publicError(w, domain.Invalid("target_branch cannot be empty when supplied"))
			return
		}
		res, err = svc.EnqueueItem(r.Context(), m.Key, store.EnqueueMergeTrainItemInput{
			Actor:                 domain.RequestOwner,
			ProjectID:             projectID,
			RequestID:             parsed.requestID,
			TargetBranch:          parsed.targetBranch,
			DependsOn:             parsed.dependsOn,
			PlanFinalCheckProfile: parsed.planFinalCheckProfile,
			ApprovalVersion:       parsed.approvalVersion,
		})
	}
	sendStoreResult(w, res, err)
}

func handleShowMergeTrainItem(w http.ResponseWriter, r *http.Request, svc *app.MergeTrainService) {
	if !requireDeliveryGroupOwnerNoQuery(w, r) {
		return
	}
	itemID := r.PathValue("item")
	if !validUUID(itemID) {
		publicError(w, domain.Invalid("canonical merge train item UUID required"))
		return
	}
	detail, err := svc.ShowItem(r.Context(), domain.RequestOwner, itemID)
	sendJSONValue(w, detail, err)
}

func handleAttachMergeTrainFix(w http.ResponseWriter, r *http.Request, svc *app.MergeTrainService) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	itemID := r.PathValue("item")
	if !validUUID(itemID) {
		publicError(w, domain.Invalid("canonical merge train item UUID required"))
		return
	}
	var dto store.AttachMergeTrainFixInput
	if !decodeStrictDeliveryJSON(w, r, &dto, []string{"expected_version", "request_id"}, []string{"expected_version", "request_id"}) {
		return
	}
	dto.Actor = domain.RequestOwner
	res, err := svc.AttachFix(r.Context(), itemID, m.Key, dto)
	sendStoreResult(w, res, err)
}

func handleDecideMergeTrainItem(w http.ResponseWriter, r *http.Request, svc *app.MergeTrainService) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	itemID := r.PathValue("item")
	if !validUUID(itemID) {
		publicError(w, domain.Invalid("canonical merge train item UUID required"))
		return
	}
	var dto store.DecideMergeTrainItemInput
	if !decodeStrictDeliveryJSON(w, r, &dto, []string{"expected_version", "action", "reason"}, []string{"expected_version", "action", "reason"}) {
		return
	}
	dto.Actor = domain.RequestOwner
	res, err := svc.DecideItem(r.Context(), itemID, m.Key, dto)
	sendStoreResult(w, res, err)
}

func handleBumpMergeTrainApproval(w http.ResponseWriter, r *http.Request, svc *app.MergeTrainService) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	itemID := r.PathValue("item")
	if !validUUID(itemID) {
		publicError(w, domain.Invalid("canonical merge train item UUID required"))
		return
	}
	var dto store.BumpMergeTrainApprovalInput
	if !decodeStrictDeliveryJSON(w, r, &dto, []string{"expected_version", "approval_version", "reason"}, []string{"expected_version", "approval_version"}) {
		return
	}
	dto.Actor = domain.RequestOwner
	res, err := svc.BumpApproval(r.Context(), itemID, m.Key, dto)
	sendStoreResult(w, res, err)
}

func handleReconcileMergeTrainItem(w http.ResponseWriter, r *http.Request, svc *app.MergeTrainService) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	itemID := r.PathValue("item")
	if !validUUID(itemID) {
		publicError(w, domain.Invalid("canonical merge train item UUID required"))
		return
	}
	var empty struct{}
	if !decodeStrictDeliveryJSON(w, r, &empty, nil, nil) {
		return
	}
	detail, err := svc.ReconcileItem(r.Context(), domain.RequestOwner, itemID, m.Key)
	if err != nil {
		if errors.Is(err, app.ErrMergeTrainTargetUnavailable) {
			Error(w, http.StatusServiceUnavailable, "recipient_unavailable", "merge train recipient unavailable during reconciliation")
			return
		}
		publicError(w, err)
		return
	}
	sendJSONValue(w, detail, nil)
}

func handleResolveMergeTrainIntent(w http.ResponseWriter, r *http.Request, svc *app.MergeTrainService) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	itemID := r.PathValue("item")
	intentID := r.PathValue("intent")
	if !validUUID(itemID) || !validUUID(intentID) {
		publicError(w, domain.Invalid("canonical item and intent UUIDs required"))
		return
	}
	var dto store.ResolveMergeTrainIntentInput
	allowed := []string{"expected_version", "resolution", "reason", "mr_id", "mr_iid", "mr_url", "external_ref", "merged_revision"}
	required := []string{"expected_version", "resolution", "reason"}
	if !decodeStrictDeliveryJSON(w, r, &dto, allowed, required) {
		return
	}
	dto.Actor = domain.RequestOwner
	res, err := svc.ResolveIntent(r.Context(), itemID, intentID, m.Key, dto)
	sendStoreResult(w, res, err)
}

func handleCancelMergeTrainItem(w http.ResponseWriter, r *http.Request, svc *app.MergeTrainService) {
	m, ok := requireDeliveryGroupOwnerMutation(w, r)
	if !ok {
		return
	}
	itemID := r.PathValue("item")
	if !validUUID(itemID) {
		publicError(w, domain.Invalid("canonical merge train item UUID required"))
		return
	}
	var dto store.CancelMergeTrainItemInput
	if !decodeStrictDeliveryJSON(w, r, &dto, []string{"expected_version", "reason"}, []string{"expected_version", "reason"}) {
		return
	}
	dto.Actor = domain.RequestOwner
	res, err := svc.CancelItem(r.Context(), itemID, m.Key, dto)
	sendStoreResult(w, res, err)
}
