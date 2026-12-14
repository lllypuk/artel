package blockreactions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const (
	defaultHTTPTimeout      = 10 * time.Second
	defaultReactionPageSize = 100
)

func newJSONHTTPClient() *http.Client {
	transport := &http.Transport{Proxy: nil}
	return &http.Client{
		Transport: transport,
		Timeout:   defaultHTTPTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func newStreamHTTPClient() *http.Client {
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		ResponseHeaderTimeout: 10 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   0,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func closeHTTPClient(c *http.Client) {
	if c == nil {
		return
	}
	if tr, ok := c.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}

func doBearerJSON(ctx context.Context, client *http.Client, endpoint, token, method, path, key string, body, out any) error {
	var payload []byte
	var err error
	if body != nil {
		payload, err = json.Marshal(body)
		if err != nil {
			return validationError{"unable to encode request payload"}
		}
	}
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint+path, reader)
	if err != nil {
		return validationError{err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	// #nosec G704 -- Numeric loopback endpoint validated via local.Endpoint; proxies and redirects disabled.
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("local API unavailable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return errors.New("invalid API response")
	}
	if len(data) > maxResponseBytes {
		return ErrResponseTooLarge
	}
	if resp.StatusCode != http.StatusOK {
		return decodeAPIError(resp.StatusCode, data)
	}
	if out == nil {
		return nil
	}
	return decodeStrictJSON(data, out)
}

// OwnerClient talks to arteld's owner-only block-reaction management and inspection routes.
type OwnerClient struct {
	endpoint string
	token    string
	http     *http.Client
}

// NewOwnerClient constructs an owner-authenticated client validated against a
// numeric IPv4 loopback endpoint.
func NewOwnerClient(endpoint, token string) (*OwnerClient, error) {
	if err := local.Endpoint(endpoint); err != nil {
		return nil, validationError{err.Error()}
	}
	if strings.TrimSpace(token) == "" {
		return nil, validationError{"owner credential required"}
	}
	return &OwnerClient{
		endpoint: endpoint,
		token:    token,
		http:     newJSONHTTPClient(),
	}, nil
}

// Close releases idle loopback HTTP connections held by the client.
func (c *OwnerClient) Close() {
	if c != nil {
		closeHTTPClient(c.http)
	}
}

// CreateBinding explicitly opts one external recipient into block reactions for requestID.
func (c *OwnerClient) CreateBinding(ctx context.Context, requestID, key string, in store.CreateBlockReactionBindingInput) (domain.BlockReactionBinding, error) {
	var out domain.BlockReactionBinding
	if !isCanonicalUUID(requestID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical request and idempotency UUIDs required"}
	}
	if !domain.ValidBlockReactionRecipientID(in.RecipientID) || len(in.TokenVerifier) != 64 {
		return out, validationError{"valid recipient_id and 64-hex token_verifier required"}
	}
	err := doBearerJSON(ctx, c.http, c.endpoint, c.token, http.MethodPost, "/acp/v1/requests/"+requestID+"/block-reaction-bindings", key, in, &out)
	return out, err
}

// ListBindings fetches one bounded chronological page of block-reaction bindings for requestID.
func (c *OwnerClient) ListBindings(ctx context.Context, requestID string, q store.BlockReactionBindingQuery) (store.BlockReactionBindingPage, error) {
	var page store.BlockReactionBindingPage
	if !isCanonicalUUID(requestID) {
		return page, validationError{"canonical request UUID required"}
	}
	if q.Status != "" && !domain.ValidBlockReactionBindingStatus(q.Status) {
		return page, validationError{"invalid binding status"}
	}
	if q.RecipientID != "" && !domain.ValidBlockReactionRecipientID(q.RecipientID) {
		return page, validationError{"invalid recipient_id"}
	}
	if q.After < 0 || q.Limit < 0 || q.Limit > maxListPageSize {
		return page, validationError{"invalid pagination parameters"}
	}
	v := url.Values{}
	if q.Status != "" {
		v.Set("status", q.Status)
	}
	if q.RecipientID != "" {
		v.Set("recipient_id", q.RecipientID)
	}
	if q.After > 0 {
		v.Set("after", strconv.FormatInt(q.After, 10))
	}
	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	path := "/acp/v1/requests/" + requestID + "/block-reaction-bindings"
	if encoded := v.Encode(); encoded != "" {
		path += "?" + encoded
	}
	err := doBearerJSON(ctx, c.http, c.endpoint, c.token, http.MethodGet, path, "", nil, &page)
	return page, err
}

// GetBinding retrieves one block-reaction binding by UUID.
func (c *OwnerClient) GetBinding(ctx context.Context, bindingID string) (domain.BlockReactionBinding, error) {
	var out domain.BlockReactionBinding
	if !isCanonicalUUID(bindingID) {
		return out, validationError{"canonical binding UUID required"}
	}
	err := doBearerJSON(ctx, c.http, c.endpoint, c.token, http.MethodGet, "/acp/v1/block-reaction-bindings/"+bindingID, "", nil, &out)
	return out, err
}

// RevokeBinding revokes an active block-reaction binding, immediately fencing scoped access.
func (c *OwnerClient) RevokeBinding(ctx context.Context, bindingID, key string, expectedVersion *int64) (domain.BlockReactionBinding, error) {
	var out domain.BlockReactionBinding
	if !isCanonicalUUID(bindingID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical binding and idempotency UUIDs required"}
	}
	path := "/acp/v1/block-reaction-bindings/" + bindingID
	if expectedVersion != nil {
		if *expectedVersion < 1 {
			return out, validationError{"positive expected_version required"}
		}
		path += "?expected_version=" + strconv.FormatInt(*expectedVersion, 10)
	}
	err := doBearerJSON(ctx, c.http, c.endpoint, c.token, http.MethodDelete, path, key, nil, &out)
	return out, err
}

func buildReactionQuery(q store.BlockReactionQuery, scoped bool) (string, error) {
	if q.After < 0 || q.Limit < 0 || q.Limit > maxListPageSize {
		return "", validationError{"invalid pagination parameters"}
	}
	if q.State != "" && !domain.ValidBlockReactionState(q.State) {
		return "", validationError{"invalid reaction state"}
	}
	v := url.Values{}
	if !scoped {
		for name, id := range map[string]string{
			"request_id": q.RequestID,
			"project_id": q.ProjectID,
			"binding_id": q.BindingID,
		} {
			if id != "" {
				if !isCanonicalUUID(id) {
					return "", validationError{"canonical " + name + " UUID required"}
				}
				v.Set(name, id)
			}
		}
		if q.RecipientID != "" {
			if !domain.ValidBlockReactionRecipientID(q.RecipientID) {
				return "", validationError{"invalid recipient_id"}
			}
			v.Set("recipient_id", q.RecipientID)
		}
	}
	if q.State != "" {
		v.Set("state", q.State)
	}
	if q.ActiveOnly {
		v.Set("active_only", "true")
	}
	if q.After > 0 {
		v.Set("after", strconv.FormatInt(q.After, 10))
	}
	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	return v.Encode(), nil
}

func buildDetailQuery(q store.BlockReactionDetailQuery) (string, error) {
	if q.AttemptsAfter < 0 || q.AttemptsLimit < 0 || q.AttemptsLimit > maxListPageSize {
		return "", validationError{"invalid attempt pagination parameters"}
	}
	v := url.Values{}
	if q.AttemptsAfter > 0 {
		v.Set("attempts_after", strconv.Itoa(q.AttemptsAfter))
	}
	if q.HasAttemptsLimit || q.AttemptsLimit > 0 {
		v.Set("attempts_limit", strconv.Itoa(q.AttemptsLimit))
	}
	return v.Encode(), nil
}

// ListReactions fetches one bounded chronological page of block reactions (owner-only).
func (c *OwnerClient) ListReactions(ctx context.Context, q store.BlockReactionQuery) (store.BlockReactionPage, error) {
	var page store.BlockReactionPage
	encoded, err := buildReactionQuery(q, false)
	if err != nil {
		return page, err
	}
	path := "/acp/v1/block-reactions"
	if encoded != "" {
		path += "?" + encoded
	}
	err = doBearerJSON(ctx, c.http, c.endpoint, c.token, http.MethodGet, path, "", nil, &page)
	return page, err
}

// GetReactionPage fetches one reaction and a bounded page of its attempts (owner-only).
func (c *OwnerClient) GetReactionPage(ctx context.Context, reactionID string, q store.BlockReactionDetailQuery) (domain.BlockReactionDetail, error) {
	var detail domain.BlockReactionDetail
	if !isCanonicalUUID(reactionID) {
		return detail, validationError{"canonical reaction UUID required"}
	}
	encoded, err := buildDetailQuery(q)
	if err != nil {
		return detail, err
	}
	path := "/acp/v1/block-reactions/" + reactionID
	if encoded != "" {
		path += "?" + encoded
	}
	err = doBearerJSON(ctx, c.http, c.endpoint, c.token, http.MethodGet, path, "", nil, &detail)
	return detail, err
}

// ResolveReaction explicitly fences an analyzing attempt or resolves an unknown reaction (owner-only).
func (c *OwnerClient) ResolveReaction(ctx context.Context, reactionID, key string, in store.ResolveBlockReactionInput) (domain.BlockReaction, error) {
	var out domain.BlockReaction
	if !isCanonicalUUID(reactionID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical reaction and idempotency UUIDs required"}
	}
	if !domain.ValidBlockReactionResolveAction(in.Action) || in.ExpectedVersion < 1 {
		return out, validationError{"valid action and positive expected_version required"}
	}
	err := doBearerJSON(ctx, c.http, c.endpoint, c.token, http.MethodPost, "/acp/v1/block-reactions/"+reactionID+"/resolve", key, in, &out)
	return out, err
}

// ScopedClient talks ONLY to the 8 binding-scoped routes for one explicit
// external block-reaction recipient using its dedicated binding secret.
type ScopedClient struct {
	endpoint     string
	bindingID    string
	token        string
	pageClient   *http.Client
	streamClient *http.Client
}

// NewScopedClient constructs a strictly binding-scoped external recipient client.
func NewScopedClient(endpoint, bindingID, token string) (*ScopedClient, error) {
	if err := local.Endpoint(endpoint); err != nil {
		return nil, validationError{err.Error()}
	}
	if !isCanonicalUUID(bindingID) {
		return nil, validationError{"canonical binding UUID required"}
	}
	if !local.ValidBlockReactionToken(token) {
		return nil, validationError{"valid prefixed block-reaction credential required"}
	}
	return &ScopedClient{
		endpoint:     endpoint,
		bindingID:    bindingID,
		token:        token,
		pageClient:   newJSONHTTPClient(),
		streamClient: newStreamHTTPClient(),
	}, nil
}

// BindingID returns the canonical binding UUID this client is scoped to.
func (c *ScopedClient) BindingID() string { return c.bindingID }

// Close releases idle HTTP connections held by the scoped client.
func (c *ScopedClient) Close() {
	if c == nil {
		return
	}
	closeHTTPClient(c.pageClient)
	closeHTTPClient(c.streamClient)
}

func (c *ScopedClient) basePath() string {
	return "/acp/v1/block-reaction-bindings/" + c.bindingID
}

// FetchEventsPage fetches one bounded replay page of work_blocked events scoped to this binding.
func (c *ScopedClient) FetchEventsPage(ctx context.Context, q store.ScopedBlockReactionEventQuery) (store.RequestEventPage, error) {
	var page store.RequestEventPage
	if q.InstanceID != "" && !isCanonicalUUID(q.InstanceID) {
		return page, validationError{"canonical instance_id UUID required"}
	}
	if q.After < 0 || q.Limit < 0 || q.Limit > maxListPageSize {
		return page, validationError{"invalid event cursor or limit"}
	}
	v := url.Values{}
	if q.InstanceID != "" {
		v.Set("instance_id", q.InstanceID)
	}
	v.Set("after", strconv.FormatInt(q.After, 10))
	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	err := doBearerJSON(ctx, c.pageClient, c.endpoint, c.token, http.MethodGet, c.basePath()+"/events?"+v.Encode(), "", nil, &page)
	return page, err
}

// ListReactions fetches one bounded chronological page of reactions scoped to this binding.
func (c *ScopedClient) ListReactions(ctx context.Context, q store.BlockReactionQuery) (store.BlockReactionPage, error) {
	var page store.BlockReactionPage
	encoded, err := buildReactionQuery(q, true)
	if err != nil {
		return page, err
	}
	path := c.basePath() + "/reactions"
	if encoded != "" {
		path += "?" + encoded
	}
	err = doBearerJSON(ctx, c.pageClient, c.endpoint, c.token, http.MethodGet, path, "", nil, &page)
	return page, err
}

// ListAllReactions paginates through every matching reaction page scoped to this
// binding, bounding page size and halving limit on the same cursor if a page
// exceeds maxResponseBytes.
func (c *ScopedClient) ListAllReactions(ctx context.Context, q store.BlockReactionQuery) ([]domain.BlockReaction, string, error) {
	if q.Limit <= 0 || q.Limit > defaultReactionPageSize {
		q.Limit = defaultReactionPageSize
	}
	var all []domain.BlockReaction
	var instanceID string
	for {
		page, err := c.ListReactions(ctx, q)
		if err != nil {
			if errors.Is(err, ErrResponseTooLarge) && q.Limit > 1 {
				q.Limit = max(1, q.Limit/2)
				continue
			}
			return nil, "", err
		}
		if !isCanonicalUUID(page.InstanceID) {
			return nil, "", errors.New("invalid reaction page instance_id")
		}
		if instanceID == "" {
			instanceID = page.InstanceID
		} else if page.InstanceID != instanceID {
			return nil, "", &APIError{Status: http.StatusConflict, Code: "reset_required", Message: "daemon instance changed during pagination"}
		}
		all = append(all, page.Reactions...)
		if !page.HasMore {
			return all, instanceID, nil
		}
		if page.NextAfter <= q.After {
			return nil, "", errors.New("non-advancing reaction pagination cursor")
		}
		q.After = page.NextAfter
	}
}

// GetReactionPage fetches one scoped reaction and a bounded page of its attempts.
func (c *ScopedClient) GetReactionPage(ctx context.Context, reactionID string, q store.BlockReactionDetailQuery) (domain.BlockReactionDetail, error) {
	var detail domain.BlockReactionDetail
	if !isCanonicalUUID(reactionID) {
		return detail, validationError{"canonical reaction UUID required"}
	}
	encoded, err := buildDetailQuery(q)
	if err != nil {
		return detail, err
	}
	path := c.basePath() + "/reactions/" + reactionID
	if encoded != "" {
		path += "?" + encoded
	}
	err = doBearerJSON(ctx, c.pageClient, c.endpoint, c.token, http.MethodGet, path, "", nil, &detail)
	return detail, err
}

// GetContext fetches the minimal sanitized typed cause context for one scoped reaction.
func (c *ScopedClient) GetContext(ctx context.Context, reactionID string) (domain.BlockReactionContext, error) {
	var out domain.BlockReactionContext
	if !isCanonicalUUID(reactionID) {
		return out, validationError{"canonical reaction UUID required"}
	}
	err := doBearerJSON(ctx, c.pageClient, c.endpoint, c.token, http.MethodGet, c.basePath()+"/reactions/"+reactionID+"/context", "", nil, &out)
	return out, err
}

// Ack acknowledges receipt of a pending reaction without starting analysis.
func (c *ScopedClient) Ack(ctx context.Context, reactionID, key string, in store.AckBlockReactionInput) (domain.BlockReaction, error) {
	var out domain.BlockReaction
	if !isCanonicalUUID(reactionID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical reaction and idempotency UUIDs required"}
	}
	if in.ExpectedVersion < 1 || !domain.ValidBlockHandlerID(in.HandlerID) {
		return out, validationError{"positive expected_version and valid handler_id required"}
	}
	err := doBearerJSON(ctx, c.pageClient, c.endpoint, c.token, http.MethodPost, c.basePath()+"/reactions/"+reactionID+"/ack", key, in, &out)
	return out, err
}

// Start transitions a received reaction into analyzing and creates a unique attempt.
func (c *ScopedClient) Start(ctx context.Context, reactionID, key string, in store.StartBlockReactionInput) (domain.BlockReactionStartResult, error) {
	var out domain.BlockReactionStartResult
	if !isCanonicalUUID(reactionID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical reaction and idempotency UUIDs required"}
	}
	if in.ExpectedVersion < 1 || !domain.ValidBlockHandlerID(in.HandlerID) {
		return out, validationError{"positive expected_version and valid handler_id required"}
	}
	err := doBearerJSON(ctx, c.pageClient, c.endpoint, c.token, http.MethodPost, c.basePath()+"/reactions/"+reactionID+"/start", key, in, &out)
	return out, err
}

type recordRecommendationWire struct {
	Classification    string                             `json:"classification"`
	CauseSummary      string                             `json:"cause_summary"`
	RecommendedAction string                             `json:"recommended_action"`
	ActionSummary     string                             `json:"action_summary"`
	Options           []domain.BlockRecommendationOption `json:"options"`
	EvidenceRefs      []string                           `json:"evidence_refs"`
}

type recordAttemptWire struct {
	Outcome        string                    `json:"outcome"`
	Recommendation *recordRecommendationWire `json:"recommendation,omitempty"`
	FailureReason  string                    `json:"failure_reason,omitempty"`
	UnknownReason  string                    `json:"unknown_reason,omitempty"`
}

// RecordAttempt submits the outcome of an active analyzing attempt using key.
func (c *ScopedClient) RecordAttempt(ctx context.Context, reactionID, attemptID, key string, in store.RecordBlockReactionAttemptInput) (domain.BlockReactionStartResult, error) {
	var out domain.BlockReactionStartResult
	if !isCanonicalUUID(reactionID) || !isCanonicalUUID(attemptID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical reaction, attempt, and idempotency UUIDs required"}
	}
	if !domain.ValidBlockReactionAttemptOutcome(in.Outcome) {
		return out, validationError{"invalid attempt outcome"}
	}
	wire := recordAttemptWire{Outcome: in.Outcome}
	switch in.Outcome {
	case domain.BlockReactionAttemptRecommended:
		if in.Recommendation == nil {
			return out, validationError{"recommendation required"}
		}
		rec := *in.Recommendation
		if err := domain.NormalizeAndValidateBlockRecommendation(&rec); err != nil {
			return out, validationError{err.Error()}
		}
		wire.Recommendation = &recordRecommendationWire{
			Classification:    rec.Classification,
			CauseSummary:      rec.CauseSummary,
			RecommendedAction: rec.RecommendedAction,
			ActionSummary:     rec.ActionSummary,
			Options:           rec.Options,
			EvidenceRefs:      rec.EvidenceRefs,
		}
	case domain.BlockReactionAttemptRetryableFailure:
		if !domain.ValidBlockReactionFailureReason(in.FailureReason) {
			return out, validationError{"valid failure_reason required"}
		}
		wire.FailureReason = in.FailureReason
	case domain.BlockReactionAttemptUnknown:
		if in.UnknownReason != "" && !domain.ValidBlockReactionUnknownReason(in.UnknownReason) {
			return out, validationError{"invalid unknown_reason"}
		}
		wire.UnknownReason = in.UnknownReason
	}
	err := doBearerJSON(ctx, c.pageClient, c.endpoint, c.token, http.MethodPost, c.basePath()+"/reactions/"+reactionID+"/attempts/"+attemptID, key, wire, &out)
	return out, err
}
