package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

type requestRoute struct {
	method, path, action string
	required, optional   string
}

var requestRoutes = []requestRoute{
	{"POST", "", "create", "project_id goal", "protocol_version review_policy execution_mode delivery_limit delivery_goal_id flow_target_branch flow_timezone flow_previous_request acceptance_checks require_plan_approval expected_head expected_project_version expected_binding_version"},
	{"GET", "", "list", "", ""},
	{"GET", "/{request}", "show", "", ""},
	{"POST", "/{request}/follow-up", "follow-up", "goal", "notes delivery_goal_id flow_target_branch flow_timezone flow_previous_request acceptance_checks"},
	{"GET", "/{request}/chain", "chain", "", ""},
	{"POST", "/{request}/start", "start", "", ""},
	{"POST", "/{request}/close", "close", "verification summary", "revision card_versions"},
	{"POST", "/{request}/reviews", "request-review", "revision verification", "card_versions retry_of review_scope"},
	{"POST", "/{request}/reviews/continue", "review-continue", "revision verification reason", "card_versions expected_block_event_id expected_review_id expected_pause_id review_scope decision_id choice responder_kind"},
	{"POST", "/{request}/reviews/pause", "review-pause", "mode expected_review_id reason", "expected_block_event_id expected_pause_id decision_id choice responder_kind"},
	{"DELETE", "/{request}/reviews/pause", "review-pause-clear", "", ""},
	{"GET", "/{request}/reviews/budget", "review-budget", "", ""},
	{"GET", "/{request}/reviews", "reviews", "", ""},
	{"GET", "/{request}/reviews/{review}", "review", "", ""},
	{"GET", "/{request}/checks", "checks", "", ""},
	{"POST", "/{request}/checks/run", "run-checks", "revision", "card_versions"},
	{"POST", "/{request}/checks/{check}/waive", "waive-check", "criteria_version revision scope reason", ""},
	{"GET", "/{request}/result", "result", "", ""},
	{"GET", "/{request}/credentials/{participant}", "credential", "", ""},
	{"POST", "/{request}/cards", "add-card", "title", "depends_on consultation spec"},
	{"GET", "/{request}/cards", "cards", "", ""},
	{"GET", "/{request}/cards/{card}", "card", "", ""},
	{"GET", "/{request}/cards/{card}/results", "card-results", "", ""},
	{"POST", "/{request}/cards/{card}/reviews", "card-request-review", "revision verification", "retry_of review_scope"},
	{"POST", "/{request}/cards/{card}/reviews/continue", "card-review-continue", "revision verification reason expected_result_version", "expected_block_event_id expected_review_id expected_pause_id review_scope decision_id choice responder_kind"},
	{"POST", "/{request}/cards/{card}/reviews/pause", "card-review-pause", "mode expected_review_id reason", "expected_block_event_id expected_pause_id decision_id choice responder_kind"},
	{"DELETE", "/{request}/cards/{card}/reviews/pause", "card-review-pause-clear", "", ""},
	{"POST", "/{request}/cards/{card}/reviews/repeat-stop/clear", "card-review-repeat-clear", "expected_stop_id expected_review_id expected_result_version expected_block_event_id reason", "strategy"},
	{"GET", "/{request}/cards/{card}/reviews/budget", "card-review-budget", "", ""},
	{"GET", "/{request}/cards/{card}/reviews", "card-reviews", "", ""},
	{"GET", "/{request}/cards/{card}/reviews/{review}", "card-review", "", ""},
	{"GET", "/{request}/cards/{card}/checks", "card-checks", "", ""},
	{"POST", "/{request}/cards/{card}/checks/run", "card-run-checks", "", "revision expected_result_version"},
	{"POST", "/{request}/cards/{card}/approve", "approve-card", "expected_version reason", "title depends_on"},
	{"POST", "/{request}/cards/{card}/transition", "move", "state expected_version", "reason revision review_action evidence artifact_content artifact_media_type cause_link"},
	{"POST", "/{request}/cards/{card}/submit-candidate", "submit-candidate", "expected_version summary", ""},
	{"GET", "/{request}/cards/{card}/transitions", "transitions", "", ""},
	{"POST", "/{request}/channel", "message", "recipient text", "responder_kind"},
	{"GET", "/{request}/channel", "channel", "", ""},
	{"POST", "/{request}/decisions", "ask", "question scope options recommendation", "review_id"},
	{"GET", "/{request}/decisions", "decisions", "", ""},
	{"POST", "/{request}/decisions/{decision}/answer", "answer", "choice", "responder_kind"},
}

func handleWorkRequestChain(w http.ResponseWriter, r *http.Request, target store.RequestTarget, workspaces *app.RequestWorkspaces, readiness *app.ProjectReadiness) {
	if target.Actor != domain.RequestOwner {
		publicError(w, &domain.Error{Code: "forbidden", Message: "operation outside assignment"})
		return
	}
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown request query"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))
	chain, err := workspaces.InspectRequestChain(ctx, target.RequestID, readiness)
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(chain)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, 200, data)
}

func enrichFollowUpResult(ctx context.Context, readiness *app.ProjectReadiness, result store.Result) store.Result {
	if result.Status != 200 || readiness == nil {
		return result
	}
	var fu domain.FollowUpCreateResult
	if err := json.Unmarshal(result.Body, &fu); err != nil {
		return result
	}
	sug := readiness.EvaluateTeamSuggestion(ctx, fu.Request.ProjectID, fu.Continuation.ParentTeam)
	fu.TeamSuggestion = &sug
	if enriched, err := json.Marshal(fu); err == nil {
		result.Body = enriched
	}
	return result
}

func needsWorkspaceTimeout(action string) bool {
	switch action {
	case "create", "start", "move", "close", "request-review", "review-continue", "review-pause", "review-pause-clear", "run-checks", "follow-up",
		"card-request-review", "card-review-continue", "card-review-pause", "card-review-pause-clear", "card-review-repeat-clear", "card-run-checks":
		return true
	default:
		return false
	}
}

func mountRequests(serverCtx context.Context, mux *http.ServeMux, s *store.Store, runtime *app.ACPRuntime, workspaces *app.RequestWorkspaces, readiness *app.ProjectReadiness, claimActivity *app.ACPClaimActivityTracker) {
	mux.HandleFunc("GET /acp/v1/events", func(w http.ResponseWriter, r *http.Request) {
		handleRequestEvents(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/events/deliveries", func(w http.ResponseWriter, r *http.Request) {
		handleRequestEventDeliveries(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/events/{event}/confirm-delivery", func(w http.ResponseWriter, r *http.Request) {
		handleConfirmRequestEventDelivery(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/stream", func(w http.ResponseWriter, r *http.Request) {
		handleRequestStream(serverCtx, w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/receipts/{key}", func(w http.ResponseWriter, r *http.Request) {
		handleGetMutationReceipt(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/requests/{request}/switch-executor", func(w http.ResponseWriter, r *http.Request) {
		handleWorkRequestSwitchExecutor(w, r, s, runtime)
	})
	mountRequestNotifications(mux, s)
	mountRequestCallbacks(mux, s)
	mountBlockReactions(serverCtx, mux, s)
	mountRequestExternalCompletion(mux, s, workspaces)
	mountRequestPlans(mux, s, claimActivity)
	mountRequestPlanApproval(mux, s, workspaces, claimActivity)
	mountRequestTechOps(mux, s, runtime, workspaces, claimActivity)
	for _, route := range requestRoutes {
		mux.HandleFunc(route.method+" /acp/v1/requests"+route.path, func(w http.ResponseWriter, r *http.Request) {
			handleWorkRequestRoute(serverCtx, w, r, s, workspaces, readiness, claimActivity, route)
		})
	}
}

type claimActivityResponseWriter struct {
	http.ResponseWriter
	tracker       *app.ACPClaimActivityTracker
	claim         string
	wroteHeader   bool
	recordedError bool
}

func (w *claimActivityResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		if code >= 400 && !w.recordedError {
			w.recordedError = true
			w.tracker.RecordError(w.claim)
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *claimActivityResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *claimActivityResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func trackClaimActivity(w http.ResponseWriter, claimActivity *app.ACPClaimActivityTracker, claim string) http.ResponseWriter {
	claimActivity.RecordCall(claim)
	if claimActivity == nil || claim == "" {
		return w
	}
	return &claimActivityResponseWriter{
		ResponseWriter: w,
		tracker:        claimActivity,
		claim:          claim,
	}
}

func handleWorkRequestRoute(
	serverCtx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	s *store.Store,
	workspaces *app.RequestWorkspaces,
	readiness *app.ProjectReadiness,
	claimActivity *app.ACPClaimActivityTracker,
	route requestRoute,
) {
	target, credential, err := requestIdentity(r, s, route.action)
	if err != nil {
		publicError(w, err)
		return
	}
	w = trackClaimActivity(w, claimActivity, target.Claim)
	if route.action == "chain" {
		handleWorkRequestChain(w, r, target, workspaces, readiness)
		return
	}
	if route.method == "GET" {
		readWorkRequest(w, r, s, workspaces, target, credential)
		return
	}
	var in store.RequestInput
	if route.method == "DELETE" {
		if target.Actor != domain.RequestOwner {
			publicError(w, &domain.Error{Code: "forbidden", Message: "operation outside assignment"})
			return
		}
		if !decodeDeleteReviewPauseInput(w, r, &in) {
			return
		}
	} else {
		if r.URL.RawQuery != "" {
			publicError(w, domain.Invalid("unknown request query"))
			return
		}
		if !decodeWorkRequestInput(w, r, route, &in) {
			return
		}
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	ctx := r.Context()
	if needsWorkspaceTimeout(route.action) {
		// Once accepted, start may create a Git branch. Finish that operation
		// and store its receipt even if the client disconnects mid-checkout.
		if route.action == "start" {
			ctx = serverCtx
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, app.WorkspaceTimeout)
		defer cancel()
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))
	}
	if route.action == "submit-candidate" {
		result, err := s.SubmitCandidateCommitIntent(ctx, target, m.Key, in.ExpectedVersion, in.Summary)
		if err != nil {
			publicError(w, err)
			return
		}
		send(w, result.Status, result.Body)
		return
	}
	result, err := workspaces.MutateRequest(ctx, target, m.Key, in)
	if err != nil {
		publicError(w, err)
		return
	}
	if route.action == "follow-up" {
		result = enrichFollowUpResult(ctx, readiness, result)
	}
	send(w, result.Status, result.Body)
}

func validateCreateOnlyFields(w http.ResponseWriter, fields map[string]json.RawMessage, in *store.RequestInput) bool {
	if _, present := fields["protocol_version"]; present &&
		in.ProtocolVersion != domain.RequestProtocolReviewFlow &&
		in.ProtocolVersion != domain.RequestProtocolTaskResult {
		publicError(w, domain.Invalid("protocol_version must be review_flow_v1 or task_result_v1"))
		return false
	}
	if _, present := fields["review_policy"]; present &&
		in.ReviewPolicy != domain.RequestReviewPolicyStrict &&
		in.ReviewPolicy != domain.RequestReviewPolicyMVP {
		publicError(w, domain.Invalid("review_policy must be strict or mvp"))
		return false
	}
	if _, present := fields["execution_mode"]; present && (in.ExecutionMode == "" || !domain.ValidExecutionMode(in.ExecutionMode)) {
		publicError(w, domain.Invalid("execution_mode must be coordinator or direct"))
		return false
	}
	if _, present := fields["expected_head"]; present && in.ExpectedHead == "" {
		publicError(w, domain.Invalid("expected_head must be non-empty when provided"))
		return false
	}
	if _, present := fields["expected_project_version"]; present && in.ExpectedProjectVersion <= 0 {
		publicError(w, domain.Invalid("expected_project_version must be a positive integer"))
		return false
	}
	if _, present := fields["expected_binding_version"]; present && in.ExpectedBindingVersion <= 0 {
		publicError(w, domain.Invalid("expected_binding_version must be a positive integer"))
		return false
	}
	return true
}

func validateCreateOrFollowUpFields(w http.ResponseWriter, action string, fields map[string]json.RawMessage, in *store.RequestInput) bool {
	if action == "create" && !validateCreateOnlyFields(w, fields, in) {
		return false
	}
	if rawChecks, present := fields["acceptance_checks"]; present {
		if err := validateStrictAcceptanceChecksJSON(rawChecks); err != nil {
			publicError(w, err)
			return false
		}
	}
	for _, pair := range []struct {
		key, val string
	}{
		{"flow_target_branch", in.FlowTargetBranch},
		{"flow_timezone", in.FlowTimezone},
		{"flow_previous_request", in.FlowPreviousRequest},
	} {
		if _, present := fields[pair.key]; present && pair.val == "" {
			publicError(w, domain.Invalid(pair.key+" must be non-empty when provided"))
			return false
		}
	}
	_, hasPrev := fields["flow_previous_request"]
	_, hasTarget := fields["flow_target_branch"]
	_, hasTZ := fields["flow_timezone"]
	if hasPrev && (hasTarget || hasTZ) {
		publicError(w, domain.Invalid("flow_target_branch and flow_timezone cannot be set when continuing a previous request"))
		return false
	}
	return true
}

func decodeWorkRequestInput(w http.ResponseWriter, r *http.Request, route requestRoute, in *store.RequestInput) bool {
	required := strings.Fields(route.required)
	allowed := append(strings.Fields(route.optional), required...)
	fields, ok := decodeResultJSONFields(w, r, in, allowed, required)
	if !ok {
		return false
	}
	if !validateWorkRequestActionFields(w, route.action, fields, in) {
		return false
	}
	if actionAcceptsResponderKind(route.action) {
		if _, present := fields["responder_kind"]; present && !domain.ValidExternalAssistanceSource(domain.ExternalAssistanceSource(in.ResponderKind)) {
			publicError(w, domain.Invalid("responder_kind must be human, initiator_agent, or unknown"))
			return false
		}
	}
	return true
}

func actionAcceptsResponderKind(action string) bool {
	switch action {
	case "message", "answer", "review-continue", "review-pause", "card-review-continue", "card-review-pause":
		return true
	default:
		return false
	}
}

func validateWorkRequestActionFields(w http.ResponseWriter, action string, fields map[string]json.RawMessage, in *store.RequestInput) bool {
	switch action {
	case "move":
		if _, present := fields["review_action"]; present && !domain.CardReviewAction(in.ReviewAction) {
			publicError(w, domain.Invalid("review_action must be accept, rework, or resubmit"))
			return false
		}
	case "create", "follow-up":
		return validateCreateOrFollowUpFields(w, action, fields, in)
	case "request-review":
		return validateReviewScopeField(w, action, fields, in)
	case "review-continue":
		return validateReviewScopeField(w, action, fields, in) && validateReviewContinueJSONFields(w, fields, in)
	case "card-request-review":
		return validateReviewScopeField(w, action, fields, in)
	case "card-review-continue":
		return validateReviewScopeField(w, action, fields, in) && validateReviewContinueJSONFields(w, fields, in)
	case "card-run-checks":
		if _, present := fields["expected_result_version"]; present && in.ExpectedResultVersion < 1 {
			publicError(w, domain.Invalid("expected_result_version must be a positive integer"))
			return false
		}
	case "review-pause", "review-pause-clear", "card-review-pause", "card-review-pause-clear":
		return validateReviewPauseJSONFields(w, action, fields, in)
	case "card-review-repeat-clear":
		return validateCardRepeatClearJSONFields(w, fields, in)
	case "ask":
		if _, present := fields["review_id"]; present && in.ReviewID == "" {
			publicError(w, domain.Invalid("canonical review_id UUID required"))
			return false
		}
	}
	return true
}

func validateCardRepeatClearJSONFields(w http.ResponseWriter, fields map[string]json.RawMessage, in *store.RequestInput) bool {
	if _, present := fields["strategy"]; present && !domain.ValidRepeatClearStrategy(in.Strategy) {
		publicError(w, domain.Invalid("strategy must be rework_new_approach or narrow_to_manual_fallback"))
		return false
	}
	return true
}

func validateReviewScopeField(w http.ResponseWriter, action string, fields map[string]json.RawMessage, in *store.RequestInput) bool {
	if _, present := fields["review_scope"]; !present {
		return true
	}
	switch action {
	case "card-request-review", "card-review-continue":
		if in.ReviewScope != domain.CardReviewScopeTask && in.ReviewScope != domain.CardReviewScopeChain {
			publicError(w, domain.Invalid("review_scope must be task or chain"))
			return false
		}
	case "request-review":
		if in.ReviewScope != "request" && in.ReviewScope != "chain" && in.ReviewScope != "integration" {
			publicError(w, domain.Invalid("review_scope must be request, chain, or integration"))
			return false
		}
	default:
		if in.ReviewScope != "request" && in.ReviewScope != "chain" {
			publicError(w, domain.Invalid("review_scope must be request or chain"))
			return false
		}
	}
	return true
}

func validateReviewContinueJSONFields(w http.ResponseWriter, fields map[string]json.RawMessage, in *store.RequestInput) bool {
	if _, present := fields["expected_block_event_id"]; present && in.ExpectedBlockEventID == "" {
		publicError(w, domain.Invalid("canonical expected_block_event_id UUID required"))
		return false
	}
	if _, present := fields["expected_review_id"]; present && in.ExpectedReviewID == "" {
		publicError(w, domain.Invalid("canonical expected_review_id UUID required"))
		return false
	}
	if _, present := fields["expected_pause_id"]; present && in.ExpectedPauseID == "" {
		publicError(w, domain.Invalid("canonical expected_pause_id UUID required"))
		return false
	}
	if _, present := fields["expected_result_version"]; present && in.ExpectedResultVersion < 1 {
		publicError(w, domain.Invalid("expected_result_version must be a positive integer"))
		return false
	}
	return validateOptionalAtomicDecisionJSONFields(w, fields, in)
}

func decodeDeleteReviewPauseInput(w http.ResponseWriter, r *http.Request, in *store.RequestInput) bool {
	params, err := parseStrictQueryParams(r)
	if err != nil {
		publicError(w, err)
		return false
	}
	for name, values := range params {
		if name != "expected_pause_id" {
			publicError(w, domain.Invalid("unknown request query"))
			return false
		}
		in.ExpectedPauseID = values[0]
	}
	if in.ExpectedPauseID == "" {
		publicError(w, domain.Invalid("canonical expected_pause_id UUID required"))
		return false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1))
	if err != nil || len(body) != 0 {
		publicError(w, domain.Invalid("request body must be empty"))
		return false
	}
	return true
}

func validateReviewPauseJSONFields(w http.ResponseWriter, action string, fields map[string]json.RawMessage, in *store.RequestInput) bool {
	if _, present := fields["expected_pause_id"]; present && in.ExpectedPauseID == "" {
		publicError(w, domain.Invalid("canonical expected_pause_id UUID required"))
		return false
	}
	if action == "review-pause-clear" || action == "card-review-pause-clear" {
		return true
	}
	if !domain.ValidReviewPauseMode(in.Mode) {
		publicError(w, domain.Invalid("mode must be local_rework or paused"))
		return false
	}
	if _, present := fields["expected_block_event_id"]; present && in.ExpectedBlockEventID == "" {
		publicError(w, domain.Invalid("canonical expected_block_event_id UUID required"))
		return false
	}
	if in.ExpectedReviewID == "" {
		publicError(w, domain.Invalid("canonical expected_review_id UUID required"))
		return false
	}
	return validateOptionalAtomicDecisionJSONFields(w, fields, in)
}

func validateOptionalAtomicDecisionJSONFields(w http.ResponseWriter, fields map[string]json.RawMessage, in *store.RequestInput) bool {
	_, hasDec := fields["decision_id"]
	_, hasChoice := fields["choice"]
	if hasDec && in.DecisionID == "" {
		publicError(w, domain.Invalid("canonical decision_id UUID required"))
		return false
	}
	if hasChoice && strings.TrimSpace(in.Choice) == "" {
		publicError(w, domain.Invalid("choice must be non-empty when provided"))
		return false
	}
	if hasDec != hasChoice {
		publicError(w, domain.Invalid("both decision_id and choice are required together"))
		return false
	}
	return true
}

func requestIdentity(r *http.Request, s *store.Store, action string) (store.RequestTarget, app.RequestCredential, error) {
	t := store.RequestTarget{Action: action, RequestID: r.PathValue("request"), CardID: r.PathValue("card"), DecisionID: r.PathValue("decision"), ReviewID: r.PathValue("review"), CheckID: r.PathValue("check")}
	var grant app.RequestCredential
	secret, _ := r.Context().Value(requestSecretKey{}).(string)
	denied := &domain.Error{Code: "unauthorized", Message: "valid request credential required"}
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if secret == "" || bearer == "" {
		return t, grant, denied
	}
	for _, id := range []string{t.RequestID, t.CardID, t.DecisionID, t.ReviewID} {
		if id != "" && !validUUID(id) {
			return t, grant, domain.Invalid("canonical resource UUID required")
		}
	}
	if t.CheckID != "" && !domain.ValidAcceptanceCheckID(t.CheckID) {
		return t, grant, domain.Invalid("canonical acceptance check identifier required")
	}
	headers := r.Header.Values("X-Artel-Participant")
	claimHeaders := r.Header.Values("X-Artel-Claim")
	owner := subtle.ConstantTimeCompare([]byte(bearer), []byte(secret)) == 1
	actor := r.Header.Get("X-Artel-Participant")
	if owner {
		if len(headers) != 0 || len(claimHeaders) != 0 {
			return t, grant, denied
		}
		t.Actor = domain.RequestOwner
		if action != "credential" {
			return t, grant, nil
		}
		actor = r.PathValue("participant")
	} else if len(headers) != 1 || len(claimHeaders) > 1 || t.RequestID == "" {
		return t, grant, denied
	}
	if actor != domain.Coordinator && !validUUID(actor) {
		return t, grant, denied
	}
	instance, err := s.RequestInstance(r.Context())
	if err != nil {
		return t, grant, err
	}
	return resolveRequestCredential(t, secret, instance, actor, bearer, claimHeaders, owner, denied)
}

func resolveRequestCredential(t store.RequestTarget, secret, instance, actor, bearer string, claimHeaders []string, owner bool, denied error) (store.RequestTarget, app.RequestCredential, error) {
	if !owner && len(claimHeaders) == 1 {
		claim := claimHeaders[0]
		if !validUUID(claim) {
			return t, app.RequestCredential{}, denied
		}
		grant := app.NewClaimCredential(secret, instance, t.RequestID, actor, claim)
		if subtle.ConstantTimeCompare([]byte(grant.Token), []byte(bearer)) != 1 {
			return t, grant, denied
		}
		t.Actor = actor
		t.Claim = claim
		return t, grant, nil
	}
	grant := app.NewRequestCredential(secret, instance, t.RequestID, actor)
	if !owner {
		if subtle.ConstantTimeCompare([]byte(grant.Token), []byte(bearer)) != 1 {
			return t, grant, denied
		}
		t.Actor = actor
	}
	return t, grant, nil
}

func readWorkRequest(w http.ResponseWriter, r *http.Request, s *store.Store, workspaces *app.RequestWorkspaces, t store.RequestTarget, grant app.RequestCredential) {
	q, err := workQuery(r, t.Action)
	if err != nil {
		publicError(w, err)
		return
	}
	var value any
	if workspaces != nil {
		value, err = workspaces.ReadRequest(r.Context(), t, q)
	} else {
		value, err = s.ReadRequest(r.Context(), t, q)
	}
	if err != nil {
		publicError(w, err)
		return
	}
	if t.Action == "credential" {
		if record, ok := r.Context().Value(daemonRecordKey{}).(local.DaemonRecord); ok {
			grant.Daemon = &record
		}
		value = grant
	}
	data, err := json.Marshal(value)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, 200, data)
}

func workQuery(r *http.Request, action string) (store.RequestQuery, error) {
	q := store.RequestQuery{Participant: r.PathValue("participant")}
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return q, domain.Invalid("invalid request query")
	}
	paged := action == "list" || action == "cards" || action == "card-results" || action == "channel" || action == "decisions" || action == "transitions" || action == "reviews" || action == "card-reviews" || action == "checks" || action == "card-checks"
	for name, values := range params {
		if !paged || len(values) != 1 {
			return q, domain.Invalid("invalid request query")
		}
		if err := applyWorkQueryParam(&q, action, name, values[0]); err != nil {
			return q, err
		}
	}
	return q, nil
}

func parsePositivePageInt(value, msg string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, domain.Invalid("invalid request page")
	}
	if n <= 0 {
		return 0, domain.Invalid(msg)
	}
	return n, nil
}

func parsePageInt64(value string) (int64, error) {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, domain.Invalid("invalid request page")
	}
	return n, nil
}

func applyWorkQueryParam(q *store.RequestQuery, action, name, value string) error {
	var err error
	switch name {
	case "project_id":
		if action != "list" {
			return domain.Invalid("project filter unavailable")
		}
		q.ProjectID = value
	case "revision":
		if action != "checks" && action != "card-checks" {
			return domain.Invalid("revision filter unavailable")
		}
		q.Revision = value
	case "waivers_after":
		if action != "checks" {
			return domain.Invalid("waivers pagination unavailable")
		}
		q.WaiversAfter, err = parsePageInt64(value)
	case "waivers_limit":
		if action != "checks" {
			return domain.Invalid("waivers pagination unavailable")
		}
		q.WaiversLimit, err = parsePositivePageInt(value, "positive page size required")
	case "version":
		if action != "card-results" {
			return domain.Invalid("version filter unavailable")
		}
		q.Version, err = parsePageInt64(value)
		if err == nil && q.Version < 1 {
			return domain.Invalid("positive result version required")
		}
	case "after":
		q.After, err = parsePageInt64(value)
	case "limit":
		q.Limit, err = parsePositivePageInt(value, "positive page size required")
	default:
		return domain.Invalid("unknown request query")
	}
	return err
}

func handleGetMutationReceipt(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if !requireOwnerNoQuery(w, r) {
		return
	}
	key := r.PathValue("key")
	if !validCanonicalNonNilUUID(key) {
		publicError(w, domain.Invalid("canonical receipt UUID required"))
		return
	}
	status, err := s.LookupMutationReceiptStatus(r.Context(), key)
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(status)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, http.StatusOK, data)
}
