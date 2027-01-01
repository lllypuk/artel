package store

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func TestCreateRequestReviewPolicyValidationAndReceiptReplay(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	proj := mustCreateProject(t, s, "review-policy-proj")

	// 1. Default omitted review_policy resolves to strict and preserves idempotent replay.
	kDefault := uuid.NewV4().String()
	res1, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, kDefault, RequestInput{
		ProjectID: proj.ID,
		Goal:      "Default strict policy",
	})
	if err != nil {
		t.Fatalf("create default request failed: %v", err)
	}
	var reqDefault domain.Request
	if err := json.Unmarshal(res1.Body, &reqDefault); err != nil {
		t.Fatal(err)
	}
	if reqDefault.ReviewPolicy != "" || reqDefault.EffectiveReviewPolicy() != domain.RequestReviewPolicyStrict || reqDefault.UsesMVPReviewPolicy() {
		t.Fatalf("expected omitted review_policy -> effective strict, got %+v", reqDefault)
	}
	// Replay with identical omitted field must match stored receipt hash.
	resReplay, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, kDefault, RequestInput{
		ProjectID: proj.ID,
		Goal:      "Default strict policy",
	})
	if err != nil || string(resReplay.Body) != string(res1.Body) {
		t.Fatalf("replay mismatch: err=%v body=%s", err, string(resReplay.Body))
	}

	// 2. Explicit mvp succeeds on task_result_v1.
	resMVP, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:    proj.ID,
		Goal:         "Explicit MVP task_result_v1",
		ReviewPolicy: domain.RequestReviewPolicyMVP,
	})
	if err != nil {
		t.Fatalf("create mvp task_result_v1 request failed: %v", err)
	}
	var reqMVP domain.Request
	if err := json.Unmarshal(resMVP.Body, &reqMVP); err != nil {
		t.Fatal(err)
	}
	if reqMVP.ReviewPolicy != domain.RequestReviewPolicyMVP || !reqMVP.UsesMVPReviewPolicy() {
		t.Fatalf("expected mvp review policy, got %+v", reqMVP)
	}

	// 3. Explicit mvp is rejected on review_flow_v1 and direct mode.
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:       proj.ID,
		ProtocolVersion: domain.RequestProtocolReviewFlow,
		ReviewPolicy:    domain.RequestReviewPolicyMVP,
		Goal:            "Forbidden mvp on review_flow_v1",
	}); err == nil {
		t.Fatal("expected error when setting review_policy=mvp on review_flow_v1")
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:     proj.ID,
		ExecutionMode: domain.ExecutionModeDirect,
		ReviewPolicy:  domain.RequestReviewPolicyMVP,
		Goal:          "Forbidden mvp on direct mode",
	}); err == nil {
		t.Fatal("expected error when setting review_policy=mvp on direct mode")
	}

	// 4. Unknown review_policy is rejected fail-closed.
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:    proj.ID,
		ReviewPolicy: "relaxed",
		Goal:         "Invalid policy",
	}); err == nil {
		t.Fatal("expected error for invalid review_policy")
	}
}
