package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mountRequestTechOps(mux *http.ServeMux, s *store.Store, runtime *app.ACPRuntime, workspaces *app.RequestWorkspaces, claimActivity *app.ACPClaimActivityTracker) {
	mux.HandleFunc("GET /acp/v1/requests/{request}/tech-ops", func(w http.ResponseWriter, r *http.Request) {
		handleListRequestTechOps(w, r, s, claimActivity)
	})
	mux.HandleFunc("POST /acp/v1/requests/{request}/tech-ops", func(w http.ResponseWriter, r *http.Request) {
		handleCreateRequestTechOp(w, r, s, runtime, workspaces, claimActivity)
	})
	mux.HandleFunc("POST /acp/v1/requests/{request}/tech-ops/{op}/retry", func(w http.ResponseWriter, r *http.Request) {
		handleRetryRequestTechOp(w, r, s, runtime, workspaces, claimActivity)
	})
}

func techOpWorkspaceContext(w http.ResponseWriter, r *http.Request) (context.Context, context.CancelFunc) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))
	return context.WithTimeout(r.Context(), app.WorkspaceTimeout)
}

func techOpPolicyForRequest(r *http.Request, s *store.Store, runtime *app.ACPRuntime, requestID string) store.TechOpPolicy {
	policy := store.TechOpPolicy{
		MaxReviewRounds:   store.DefaultReviewMaxRounds,
		CheckUnavailable:  true,
		ReviewUnavailable: true,
	}
	if runtime == nil || s == nil {
		return policy
	}
	snap := runtime.Snapshot()
	if snap == nil {
		return policy
	}
	projectID, err := s.RequestProjectID(r.Context(), requestID)
	if err != nil || projectID == "" {
		return policy
	}
	proj, configured := snap.Resolved.Config.Projects[projectID]
	if configured {
		policy.CheckUnavailable = proj.DeliveryChecks == nil
		policy.ReviewUnavailable = proj.Review == nil
	}
	if dc, ok := snap.DeliveryChecks[projectID]; ok && len(dc.Checks) > 0 {
		policy.DefaultCheckProfile = dc.Default
		if configured && proj.DeliveryChecks != nil && proj.DeliveryChecks.Default != "" {
			policy.DefaultCheckProfile = proj.DeliveryChecks.Default
		}
		policy.AllowedCheckProfiles = make(map[string]bool, len(dc.Checks))
		policy.CheckProfileDigests = make(map[string]string, len(dc.Checks))
		for name, spec := range dc.Checks {
			policy.AllowedCheckProfiles[name] = true
			policy.CheckProfileDigests[name] = app.AcceptanceCheckConfigDigest(spec, dc.Timeout)
		}
	}
	if rp, ok := snap.ReviewPolicies[projectID]; ok && rp.MaxRounds > 0 {
		policy.MaxReviewRounds = rp.MaxRounds
		if rp.Unavailable {
			policy.ReviewUnavailable = true
		}
	} else if configured && proj.Review != nil && proj.Review.MaxRounds > 0 {
		policy.MaxReviewRounds = proj.Review.MaxRounds
	}
	return policy
}

func handleListRequestTechOps(w http.ResponseWriter, r *http.Request, s *store.Store, claimActivity *app.ACPClaimActivityTracker) {
	target, _, err := requestIdentity(r, s, "tech-ops-list")
	if err != nil {
		publicError(w, err)
		return
	}
	w = trackClaimActivity(w, claimActivity, target.Claim)
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown request query"))
		return
	}
	ops, err := s.ListRequestTechOps(r.Context(), target)
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(struct {
		Items []domain.RequestTechOp `json:"items"`
	}{Items: ops})
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, http.StatusOK, data)
}

func handleCreateRequestTechOp(w http.ResponseWriter, r *http.Request, s *store.Store, runtime *app.ACPRuntime, workspaces *app.RequestWorkspaces, claimActivity *app.ACPClaimActivityTracker) {
	target, _, err := requestIdentity(r, s, "tech-op-create")
	if err != nil {
		publicError(w, err)
		return
	}
	w = trackClaimActivity(w, claimActivity, target.Claim)
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown request query"))
		return
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	var in domain.CreateTechOpInput
	required := []string{"card_id", "expected_version", "revision", "kind"}
	allowed := []string{"card_id", "expected_version", "revision", "kind", "profile"}
	fields, ok := decodeResultJSONFields(w, r, &in, allowed, required)
	if !ok {
		return
	}
	if !domain.ValidTechOpKind(in.Kind) {
		publicError(w, domain.Invalid("kind must be candidate_check or candidate_review"))
		return
	}
	if _, hasProfile := fields["profile"]; hasProfile {
		if in.Kind != domain.TechOpKindCandidateCheck {
			publicError(w, domain.Invalid("profile is only supported for candidate_check"))
			return
		}
		if in.Profile == "" {
			publicError(w, domain.Invalid("profile must be non-empty when provided"))
			return
		}
	}
	policy := techOpPolicyForRequest(r, s, runtime, target.RequestID)
	opCtx, cancel := techOpWorkspaceContext(w, r)
	defer cancel()
	pre, err := s.PreflightCreateRequestTechOp(opCtx, target, m.Key, in, policy)
	if err != nil {
		publicError(w, err)
		return
	}
	if pre.Replay != nil {
		send(w, pre.Replay.Status, pre.Replay.Body)
		return
	}
	if pre.NeedsTipVerify && workspaces != nil {
		if err := workspaces.VerifyCandidateReviewTip(opCtx, target.RequestID, pre.CardID, pre.Revision); err != nil {
			publicError(w, err)
			return
		}
	}
	res, err := s.CreateRequestTechOp(opCtx, target, m.Key, in, policy)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, res.Status, res.Body)
}

func handleRetryRequestTechOp(w http.ResponseWriter, r *http.Request, s *store.Store, runtime *app.ACPRuntime, workspaces *app.RequestWorkspaces, claimActivity *app.ACPClaimActivityTracker) {
	target, _, err := requestIdentity(r, s, "tech-op-retry")
	if err != nil {
		publicError(w, err)
		return
	}
	w = trackClaimActivity(w, claimActivity, target.Claim)
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown request query"))
		return
	}
	opID := r.PathValue("op")
	if !validUUID(opID) {
		publicError(w, domain.Invalid("canonical technical operation UUID required"))
		return
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	var empty struct{}
	if _, ok := decodeResultJSONFields(w, r, &empty, nil, nil); !ok {
		return
	}
	policy := techOpPolicyForRequest(r, s, runtime, target.RequestID)
	opCtx, cancel := techOpWorkspaceContext(w, r)
	defer cancel()
	pre, err := s.PreflightRetryRequestTechOp(opCtx, target, m.Key, opID, policy)
	if err != nil {
		publicError(w, err)
		return
	}
	if pre.Replay != nil {
		send(w, pre.Replay.Status, pre.Replay.Body)
		return
	}
	if pre.NeedsTipVerify && workspaces != nil {
		if err := workspaces.VerifyCandidateReviewTip(opCtx, target.RequestID, pre.CardID, pre.Revision); err != nil {
			publicError(w, err)
			return
		}
	}
	res, err := s.RetryRequestTechOp(opCtx, target, m.Key, opID, policy)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, res.Status, res.Body)
}
