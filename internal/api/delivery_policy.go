package api

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

type deliverRevisionDTO struct {
	Action                domain.DeliveryAction `json:"action"`
	Revision              string                `json:"revision"`
	TargetBranch          string                `json:"target_branch,omitempty"`
	ExpectedResultVersion *int64                `json:"expected_result_version,omitempty"`
}

// WithRevisionDelivery configures the RevisionDeliveryService used by the HTTP
// API. Production arteld omits this option (using a nil target / local-only
// mode); tests may inject a test-only DeliveryTarget to verify the real
// decision, persistence, and recovery path over HTTP.
func WithRevisionDelivery(svc *app.RevisionDeliveryService) Option {
	return func(c *serverConfig) {
		c.revisionDelivery = svc
	}
}

func mountDeliveryPolicy(mux *http.ServeMux, s *store.Store, svc *app.RevisionDeliveryService) {
	mux.HandleFunc("GET /v1/projects/{id}/delivery-policy", func(w http.ResponseWriter, r *http.Request) {
		handleGetProjectDeliveryPolicy(w, r, s)
	})
	mux.HandleFunc("PUT /v1/projects/{id}/delivery-policy", func(w http.ResponseWriter, r *http.Request) {
		handlePutProjectDeliveryPolicy(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/requests/{request}/delivery-policy", func(w http.ResponseWriter, r *http.Request) {
		handleGetRequestDeliveryPolicy(w, r, s)
	})
	mux.HandleFunc("PUT /acp/v1/requests/{request}/delivery-policy", func(w http.ResponseWriter, r *http.Request) {
		handlePutRequestDeliveryPolicy(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/requests/{request}/deliveries", func(w http.ResponseWriter, r *http.Request) {
		handleListRevisionDeliveries(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/requests/{request}/deliveries", func(w http.ResponseWriter, r *http.Request) {
		handleDeliverRevision(w, r, svc)
	})
	mux.HandleFunc("GET /acp/v1/requests/{request}/deliveries/{delivery}", func(w http.ResponseWriter, r *http.Request) {
		handleGetRevisionDelivery(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/requests/{request}/deliveries/{delivery}/resolve", func(w http.ResponseWriter, r *http.Request) {
		handleResolveRevisionDelivery(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/requests/{request}/cards/{card}/deliveries", func(w http.ResponseWriter, r *http.Request) {
		handleListCardDeliveries(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/requests/{request}/cards/{card}/deliveries", func(w http.ResponseWriter, r *http.Request) {
		handleDeliverCard(w, r, svc)
	})
	mux.HandleFunc("GET /acp/v1/requests/{request}/cards/{card}/deliveries/{delivery}", func(w http.ResponseWriter, r *http.Request) {
		handleGetCardDelivery(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/requests/{request}/cards/{card}/deliveries/{delivery}/resolve", func(w http.ResponseWriter, r *http.Request) {
		handleResolveCardDelivery(w, r, s)
	})
}

func handleGetProjectDeliveryPolicy(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown query parameter"))
		return
	}
	projectID := r.PathValue("id")
	if !validCanonicalNonNilUUID(projectID) {
		publicError(w, domain.Invalid("canonical project UUID required"))
		return
	}
	policy, err := s.ProjectDeliveryPolicy(r.Context(), projectID)
	sendJSONValue(w, policy, err)
}

func handlePutProjectDeliveryPolicy(w http.ResponseWriter, r *http.Request, s *store.Store) {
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
	var in store.SetProjectDeliveryPolicyInput
	allowed := []string{"expected_version", "publish_branch", "create_pull_request", "merge_target_branch", "release"}
	if !decodeResultJSON(w, r, &in, allowed, []string{"expected_version"}) {
		return
	}
	res, err := s.SetProjectDeliveryPolicy(r.Context(), projectID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleGetRequestDeliveryPolicy(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if !requireOwnerNoQuery(w, r) {
		return
	}
	reqID := r.PathValue("request")
	if !validCanonicalNonNilUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	policy, err := s.RequestDeliveryPolicy(r.Context(), reqID)
	sendJSONValue(w, policy, err)
}

func handlePutRequestDeliveryPolicy(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	reqID := r.PathValue("request")
	if !validCanonicalNonNilUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	var in store.SetRequestDeliveryPolicyInput
	allowed := []string{"expected_version", "publish_branch", "create_pull_request", "merge_target_branch", "release"}
	if !decodeResultJSON(w, r, &in, allowed, []string{"expected_version"}) {
		return
	}
	res, err := s.SetRequestDeliveryPolicy(r.Context(), reqID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleListRevisionDeliveries(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if err := requireRequestOwner(r); err != nil {
		publicError(w, err)
		return
	}
	reqID := r.PathValue("request")
	if !validCanonicalNonNilUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	after, limit, ok := parseDeliveryPageQuery(w, r)
	if !ok {
		return
	}
	page, err := s.ListRevisionDeliveries(r.Context(), reqID, after, limit)
	sendJSONValue(w, page, err)
}

func handleDeliverRevision(w http.ResponseWriter, r *http.Request, svc *app.RevisionDeliveryService) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	reqID := r.PathValue("request")
	if !validCanonicalNonNilUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	var dto deliverRevisionDTO
	if !decodeResultJSON(w, r, &dto, []string{"action", "revision"}, []string{"action", "revision"}) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))

	res, err := svc.DeliverResult(ctx, app.DeliverRevisionInput{
		Actor:          domain.RequestOwner,
		RequestID:      reqID,
		IdempotencyKey: m.Key,
		Action:         dto.Action,
		Revision:       dto.Revision,
	})
	sendStoreResult(w, res, err)
}

func handleGetRevisionDelivery(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if !requireOwnerNoQuery(w, r) {
		return
	}
	reqID := r.PathValue("request")
	deliveryID := r.PathValue("delivery")
	if !validCanonicalNonNilUUID(reqID) || !validCanonicalNonNilUUID(deliveryID) {
		publicError(w, domain.Invalid("canonical request and delivery UUIDs required"))
		return
	}
	detail, err := s.RevisionDeliveryDetail(r.Context(), reqID, deliveryID)
	sendJSONValue(w, detail, err)
}

func handleResolveRevisionDelivery(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	reqID := r.PathValue("request")
	deliveryID := r.PathValue("delivery")
	if !validCanonicalNonNilUUID(reqID) || !validCanonicalNonNilUUID(deliveryID) {
		publicError(w, domain.Invalid("canonical request and delivery UUIDs required"))
		return
	}
	var in store.ResolveRevisionDeliveryInput
	allowed := []string{"expected_version", "resolution", "reason", "external_ref"}
	required := []string{"expected_version", "resolution", "reason"}
	if !decodeResultJSON(w, r, &in, allowed, required) {
		return
	}
	res, err := s.ResolveRevisionDelivery(r.Context(), reqID, deliveryID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleListCardDeliveries(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if err := requireRequestOwner(r); err != nil {
		publicError(w, err)
		return
	}
	reqID := r.PathValue("request")
	cardID := r.PathValue("card")
	if !validCanonicalNonNilUUID(reqID) || !validCanonicalNonNilUUID(cardID) {
		publicError(w, domain.Invalid("canonical request and card UUIDs required"))
		return
	}
	after, limit, ok := parseDeliveryPageQuery(w, r)
	if !ok {
		return
	}
	page, err := s.ListCardDeliveries(r.Context(), reqID, cardID, after, limit)
	sendJSONValue(w, page, err)
}

func parseDeliveryPageQuery(w http.ResponseWriter, r *http.Request) (int64, int, bool) {
	params, err := parseStrictQueryParams(r)
	if err != nil {
		publicError(w, err)
		return 0, 0, false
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
				err = domain.Invalid("invalid delivery page limit")
			}
		default:
			err = domain.Invalid("unknown request query")
		}
		if err != nil {
			publicError(w, domain.Invalid("invalid delivery query"))
			return 0, 0, false
		}
	}
	return after, limit, true
}

func handleDeliverCard(w http.ResponseWriter, r *http.Request, svc *app.RevisionDeliveryService) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	reqID := r.PathValue("request")
	cardID := r.PathValue("card")
	if !validCanonicalNonNilUUID(reqID) || !validCanonicalNonNilUUID(cardID) {
		publicError(w, domain.Invalid("canonical request and card UUIDs required"))
		return
	}
	var dto deliverRevisionDTO
	if !decodeResultJSON(w, r, &dto, []string{"action", "revision", "target_branch", "expected_result_version"}, []string{"action", "revision"}) {
		return
	}
	var expectedResultVersion int64
	if dto.ExpectedResultVersion != nil {
		if *dto.ExpectedResultVersion < 1 {
			publicError(w, domain.Invalid("expected_result_version must be a positive integer"))
			return
		}
		expectedResultVersion = *dto.ExpectedResultVersion
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))

	res, err := svc.DeliverCardResult(ctx, app.DeliverCardInput{
		Actor:                 domain.RequestOwner,
		RequestID:             reqID,
		CardID:                cardID,
		IdempotencyKey:        m.Key,
		Action:                dto.Action,
		Revision:              dto.Revision,
		TargetBranch:          dto.TargetBranch,
		ExpectedResultVersion: expectedResultVersion,
	})
	sendStoreResult(w, res, err)
}

func handleGetCardDelivery(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if !requireOwnerNoQuery(w, r) {
		return
	}
	reqID := r.PathValue("request")
	cardID := r.PathValue("card")
	deliveryID := r.PathValue("delivery")
	if !validCanonicalNonNilUUID(reqID) || !validCanonicalNonNilUUID(cardID) || !validCanonicalNonNilUUID(deliveryID) {
		publicError(w, domain.Invalid("canonical request, card, and delivery UUIDs required"))
		return
	}
	detail, err := s.CardDeliveryDetail(r.Context(), reqID, cardID, deliveryID)
	sendJSONValue(w, detail, err)
}

func handleResolveCardDelivery(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	reqID := r.PathValue("request")
	cardID := r.PathValue("card")
	deliveryID := r.PathValue("delivery")
	if !validCanonicalNonNilUUID(reqID) || !validCanonicalNonNilUUID(cardID) || !validCanonicalNonNilUUID(deliveryID) {
		publicError(w, domain.Invalid("canonical request, card, and delivery UUIDs required"))
		return
	}
	var in store.ResolveRevisionDeliveryInput
	allowed := []string{"expected_version", "resolution", "reason", "external_ref"}
	required := []string{"expected_version", "resolution", "reason"}
	if !decodeResultJSON(w, r, &in, allowed, required) {
		return
	}
	res, err := s.ResolveCardDelivery(r.Context(), reqID, cardID, deliveryID, m.Key, in)
	sendStoreResult(w, res, err)
}
