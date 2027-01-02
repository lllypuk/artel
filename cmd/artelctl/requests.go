package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

type requestCommand struct{ method, path, fields string }

// Placeholders use the matching CLI flag. Fields name JSON body or GET query
// parameters. Repeated --option and --depends-on preserve argument order.
var requestCommands = map[string]requestCommand{
	"create":              {"POST", "", "project_id protocol_version review_policy goal execution_mode delivery_goal_id flow_target_branch flow_timezone flow_previous_request acceptance_checks require_plan_approval expected_head"},
	"list":                {"GET", "", "project_id after limit"},
	"show":                {"GET", "/{request}", ""},
	"follow-up":           {"POST", "/{request}/follow-up", "goal notes delivery_goal_id flow_target_branch flow_timezone flow_previous_request acceptance_checks"},
	"chain":               {"GET", "/{request}/chain", ""},
	"start":               {"POST", "/{request}/start", ""},
	"close":               {"POST", "/{request}/close", "revision verification summary card_versions"},
	"request-review":      {"POST", "/{request}/reviews", "revision verification card_versions retry_of review_scope"},
	"review-continue":     {"POST", "/{request}/reviews/continue", "revision verification reason card_versions expected_block_event_id expected_review_id expected_pause_id expected_result_version review_scope decision_id choice responder_kind"},
	"review-pause":        {"POST", "/{request}/reviews/pause", "mode expected_review_id reason expected_block_event_id expected_pause_id decision_id choice responder_kind"},
	"review-resume":       {"DELETE", "/{request}/reviews/pause", "expected_pause_id"},
	"review-repeat-clear": {"POST", "/{request}/cards/{card}/reviews/repeat-stop/clear", "expected_stop_id expected_review_id expected_result_version expected_block_event_id strategy reason"},
	"review-budget":       {"GET", "/{request}/reviews/budget", ""},
	"reviews":             {"GET", "/{request}/reviews", "after limit"},
	"review":              {"GET", "/{request}/reviews/{review}", ""},
	"checks":              {"GET", "/{request}/checks", "after limit waivers_after waivers_limit revision"},
	"run-checks":          {"POST", "/{request}/checks/run", "revision card_versions"},
	"waive-check":         {"POST", "/{request}/checks/{check}/waive", "criteria_version revision scope reason"},
	"result":              {"GET", "/{request}/result", ""},
	"credential":          {"GET", "/{request}/credentials/{participant}", ""},
	"add-card":            {"POST", "/{request}/cards", "title depends_on consultation subject expected_result deliverable_kind delivery_target acceptance_criteria verification_method manual_fallback exclusions"},
	"cards":               {"GET", "/{request}/cards", "after limit"},
	"card":                {"GET", "/{request}/cards/{card}", ""},
	"card-results":        {"GET", "/{request}/cards/{card}/results", "after limit version"},
	"approve-card":        {"POST", "/{request}/cards/{card}/approve", "expected_version reason title depends_on"},
	"move":                {"POST", "/{request}/cards/{card}/transition", "state expected_version reason revision review_action evidence artifact_content artifact_media_type prior_review_id prior_finding_id cause_criterion cause_mechanism cause_effect"},
	"submit-candidate":    {"POST", "/{request}/cards/{card}/submit-candidate", "expected_version summary"},
	"switch-executor":     {"POST", "/{request}/switch-executor", "profile version role card_id expected_block_event_id"},
	"transitions":         {"GET", "/{request}/cards/{card}/transitions", "after limit"},
	"message":             {"POST", "/{request}/channel", "recipient text responder_kind"},
	"channel":             {"GET", "/{request}/channel", "after limit"},
	"ask":                 {"POST", "/{request}/decisions", "question scope options recommendation review_id"},
	"decisions":           {"GET", "/{request}/decisions", "after limit"},
	"answer":              {"POST", "/{request}/decisions/{decision}/answer", "choice responder_kind"},
}

const requestsUsage = "artelctl requests create|list|show|follow-up|chain|start|close|request-review|review-continue|review-pause|review-resume|review-repeat-clear|review-budget|reviews|review|checks|run-checks|waive-check|tech-ops|result|external-completion|close-external|credential|add-card|cards|card|card-results|approve-card|move|submit-candidate|switch-executor|transitions|message|channel|plan|save-plan|proposals|plan-decision|research-retry|plan-reapproval|ask|decisions|answer|events|watch|event-deliveries|confirm-event-delivery|delivery-policy|deliveries|delivery|delivery-resolve [flags]\nRun artelctl requests COMMAND --help for its options."

type requestCLI struct {
	method, path, endpoint, token, agentFile, key, output, format string
	ids                                                           map[string]*string
	optionalCard                                                  *string
	body                                                          map[string]any
	query                                                         url.Values
	clearDependsOn                                                bool
	clearDependsOnSet                                             bool
	dependsOnSet                                                  bool
}

func requestCommandSupportsOptionalCard(command string) bool {
	switch command {
	case "request-review", "review-continue", "review-pause", "review-resume", "review-budget", "reviews", "review", "checks", "run-checks":
		return true
	default:
		return false
	}
}

func requestFieldFlagName(field string) string {
	switch field {
	case "project_id":
		return "project"
	case "protocol_version":
		return "protocol"
	case "execution_mode":
		return "mode"
	case "flow_target_branch":
		return "flow-target"
	case "card_versions":
		return "card-version"
	case "options":
		return "option"
	case "notes":
		return "note"
	case "acceptance_checks":
		return "check"
	case "card_id":
		return "card"
	default:
		return strings.ReplaceAll(field, "_", "-")
	}
}

func (c *requestCLI) addField(fs *flag.FlagSet, field string) {
	name := requestFieldFlagName(field)
	if field == "consultation" || field == "require_plan_approval" {
		fs.BoolFunc(name, field, func(value string) error {
			b, err := strconv.ParseBool(value)
			if err != nil {
				return errors.New("boolean value required")
			}
			c.body[field] = b
			return nil
		})
		return
	}
	fs.Func(name, field, func(value string) error {
		if c.method == "GET" || c.method == "DELETE" {
			if value == "" {
				return errors.New("non-empty value required")
			}
			c.query.Set(field, value)
			return nil
		}
		return c.setPostFieldValue(field, value)
	})
}

func (c *requestCLI) setTaskSpecPostField(field, value string) error {
	if field == "deliverable_kind" && value != domain.DeliverableKindGit && value != domain.DeliverableKindArtifact {
		return errors.New("invalid deliverable-kind (expected git or artifact)")
	}
	if field == "delivery_target" && value != domain.DeliveryTargetLocal && value != domain.DeliveryTargetMR {
		return errors.New("invalid delivery-target (expected local or mr)")
	}
	specMap, _ := c.body["spec"].(map[string]any)
	if specMap == nil {
		specMap = map[string]any{}
		c.body["spec"] = specMap
	}
	specMap[field] = value
	return nil
}

func (c *requestCLI) setCauseLinkPostField(field, value string) error {
	if value == "" {
		return errors.New("non-empty value required")
	}
	linkMap, _ := c.body["cause_link"].(map[string]any)
	if linkMap == nil {
		linkMap = map[string]any{}
		c.body["cause_link"] = linkMap
	}
	switch field {
	case "prior_review_id", "prior_finding_id":
		linkMap[field] = value
	case "cause_criterion":
		linkMap["criterion"] = value
	case "cause_mechanism":
		linkMap["mechanism"] = value
	case "cause_effect":
		linkMap["effect"] = value
	}
	return nil
}

func (c *requestCLI) setEnumPostField(field, value string) (bool, error) {
	switch field {
	case "protocol_version":
		if value != domain.RequestProtocolReviewFlow && value != domain.RequestProtocolTaskResult {
			return true, errors.New("invalid protocol (expected review_flow_v1 or task_result_v1)")
		}
	case "review_policy":
		if value != domain.RequestReviewPolicyStrict && value != domain.RequestReviewPolicyMVP {
			return true, errors.New("invalid review-policy (expected strict or mvp)")
		}
	case "execution_mode":
		if value == "" || !domain.ValidExecutionMode(value) {
			return true, errors.New("invalid mode (expected coordinator or direct)")
		}
	case "review_action":
		if !domain.CardReviewAction(value) {
			return true, errors.New("invalid review-action (expected accept, rework or resubmit)")
		}
	case "responder_kind":
		if !domain.ValidExternalAssistanceSource(domain.ExternalAssistanceSource(value)) {
			return true, errors.New("invalid responder-kind (expected human, initiator_agent or unknown)")
		}
	case "mode":
		if !domain.ValidReviewPauseMode(value) {
			return true, errors.New("invalid mode (expected local_rework or paused)")
		}
	case "strategy":
		if !domain.ValidRepeatClearStrategy(value) {
			return true, errors.New("invalid strategy (expected rework_new_approach or narrow_to_manual_fallback)")
		}
	default:
		return false, nil
	}
	c.body[field] = value
	return true, nil
}

func (c *requestCLI) setPostFieldValue(field, value string) error {
	if handled, err := c.setEnumPostField(field, value); handled {
		return err
	}
	switch field {
	case "options", "depends_on", "card_versions", "notes":
		if field == "depends_on" {
			c.dependsOnSet = true
		}
		values, _ := c.body[field].([]string)
		c.body[field] = append(values, value)
	case "expected_version", "criteria_version", "expected_result_version":
		v, err := strconv.ParseInt(value, 10, 64)
		if err != nil || v < 1 {
			return errors.New("positive version required")
		}
		c.body[field] = v
	case "acceptance_checks":
		spec, err := parseCLIAcceptanceCheckSpec(value)
		if err != nil {
			return err
		}
		existing, _ := c.body[field].([]domain.AcceptanceCheckSpec)
		c.body[field] = append(existing, spec)
	case "subject", "expected_result", "deliverable_kind", "delivery_target", "acceptance_criteria", "verification_method", "manual_fallback", "exclusions":
		return c.setTaskSpecPostField(field, value)
	case "prior_review_id", "prior_finding_id", "cause_criterion", "cause_mechanism", "cause_effect":
		return c.setCauseLinkPostField(field, value)
	case "flow_target_branch", "flow_timezone", "flow_previous_request", "expected_head", "profile", "version", "role", "card_id", "expected_block_event_id", "expected_review_id", "expected_pause_id", "expected_stop_id", "decision_id", "review_id":
		if value == "" {
			return errors.New("non-empty value required")
		}
		c.body[field] = value
	default:
		c.body[field] = value
	}
	return nil
}

func requestFlags(command string, spec requestCommand, errOut io.Writer) (*flag.FlagSet, *requestCLI) {
	fs := flag.NewFlagSet("artelctl requests "+command, flag.ContinueOnError)
	fs.SetOutput(errOut)
	c := &requestCLI{method: spec.method, path: "/acp/v1/requests" + spec.path, ids: map[string]*string{}, body: map[string]any{}, query: url.Values{}}
	fs.StringVar(&c.endpoint, "endpoint", "", "local daemon URL (owner mode defaults to ARTEL_ENDPOINT or local discovery)")
	fs.StringVar(&c.token, "token-file", "", "private owner credential (owner mode defaults to ARTEL_TOKEN_FILE or XDG owner token)")
	fs.StringVar(&c.agentFile, "agent-file", "", "private assignment credential (defaults to ARTEL_REQUEST_CREDENTIAL_FILE)")
	if c.method == "POST" || c.method == "DELETE" {
		fs.StringVar(&c.key, "request-id", "", "idempotency UUID for this mutation")
	}
	if command == "credential" {
		fs.StringVar(&c.output, "output", "", "new private assignment credential file")
	}
	if command == "result" || command == "cards" || command == "card" || command == "transitions" {
		fs.StringVar(&c.format, "format", outputFormatJSON, "output format (json|text)")
	}
	if command == "approve-card" {
		fs.BoolFunc("clear-depends-on", "clear card dependencies (send empty depends_on array)", func(value string) error {
			b, err := strconv.ParseBool(value)
			if err != nil {
				return errors.New("boolean value required")
			}
			c.clearDependsOnSet = true
			c.clearDependsOn = b
			return nil
		})
	}
	for _, id := range []string{"request", "card", "decision", "participant", "review", "check"} {
		if strings.Contains(c.path, "{"+id+"}") {
			c.ids[id] = fs.String(id, "", id+" identifier")
		}
	}
	if requestCommandSupportsOptionalCard(command) {
		c.optionalCard = fs.String("card", "", "optional card UUID for per-task operation (task_result_v1)")
	}
	for _, field := range strings.Fields(spec.fields) {
		c.addField(fs, field)
	}
	return fs, c
}

func (c *requestCLI) client() (resultOwnerClient, error) {
	if c.agentFile == "" {
		return newResultClient(c.endpoint, c.token)
	}
	var grant app.RequestCredential
	data, err := local.ReadPrivateFile(c.agentFile)
	if err != nil || json.Unmarshal(data, &grant) != nil || !validCanonicalID(grant.RequestID) || len(grant.Token) != 64 || grant.Participant != domain.Coordinator && !validCanonicalID(grant.Participant) || grant.Claim != "" && !validCanonicalID(grant.Claim) {
		return resultOwnerClient{}, errors.New("invalid assignment credential")
	}
	if id, ok := c.ids["request"]; ok && *id == "" {
		*id = grant.RequestID
	}
	connection, err := grantDaemon(c.endpoint, grant)
	if err != nil {
		return resultOwnerClient{}, err
	}
	client := newAuthenticatedClient(connection, grant.Token)
	client.participant = grant.Participant
	client.claim = grant.Claim
	return client, nil
}

func grantDaemon(endpoint string, grant app.RequestCredential) (local.DaemonConnection, error) {
	if grant.Daemon == nil {
		if grant.Claim != "" {
			return local.DaemonConnection{}, errors.New("assignment credential has no verified daemon identity; obtain a new grant")
		}
		return discoverDaemon(endpoint)
	}
	if grant.Claim != "" {
		return local.PinnedDaemon(endpoint, *grant.Daemon)
	}
	pinned, err := local.PinnedDaemon("", *grant.Daemon)
	if err != nil {
		return local.DaemonConnection{}, err
	}
	discovered, err := discoverDaemon(endpoint)
	if err != nil {
		return local.PinnedDaemon(endpoint, *grant.Daemon)
	}
	if !pinned.SameDatabase(discovered) {
		return local.DaemonConnection{}, errors.New("assignment credential belongs to a different daemon database")
	}
	return discovered, nil
}

func (c *requestCLI) prepare() error {
	if c.optionalCard != nil && *c.optionalCard != "" {
		if !validCanonicalID(*c.optionalCard) {
			return errors.New("invalid card identifier")
		}
		c.path = strings.Replace(c.path, "/{request}/", "/{request}/cards/"+*c.optionalCard+"/", 1)
	}
	for id, value := range c.ids {
		valid := validCanonicalID(*value) ||
			(id == "participant" && *value == domain.Coordinator) ||
			(id == "check" && domain.ValidAcceptanceCheckID(*value))
		if !valid {
			return errors.New("invalid " + id + " identifier")
		}
		c.path = strings.ReplaceAll(c.path, "{"+id+"}", *value)
	}
	if c.method == "POST" || c.method == "DELETE" {
		key, err := resultKey(c.key)
		if err != nil {
			return err
		}
		c.key = key
	}
	if len(c.query) > 0 {
		c.path += "?" + c.query.Encode()
	}
	return nil
}

func (c *requestCLI) resolveAuthAndEndpoint(fs *flag.FlagSet) error {
	var endpointSet, tokenSet, agentSet bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "endpoint":
			endpointSet = true
		case "token-file":
			tokenSet = true
		case "agent-file":
			agentSet = true
		}
	})
	if endpointSet && c.endpoint == "" {
		return errors.New("invalid loopback endpoint")
	}
	envToken := strings.TrimSpace(os.Getenv("ARTEL_TOKEN_FILE"))
	envEndpoint := strings.TrimSpace(os.Getenv("ARTEL_ENDPOINT"))
	if !agentSet {
		c.agentFile = strings.TrimSpace(os.Getenv("ARTEL_REQUEST_CREDENTIAL_FILE"))
	}
	if c.agentFile != "" {
		if tokenSet && c.token != "" {
			return errors.New("choose one credential")
		}
		if !agentSet && !tokenSet && envToken != "" {
			return errors.New("choose one credential")
		}
		// Keep --agent-file and ARTEL_REQUEST_CREDENTIAL_FILE isolated from owner env defaults.
		return nil
	}
	if !tokenSet && envToken != "" {
		c.token = envToken
	}
	if !endpointSet && envEndpoint != "" {
		c.endpoint = envEndpoint
	}
	return nil
}

func (c *requestCLI) validateOptions(command string, fs *flag.FlagSet) error {
	if err := c.resolveAuthAndEndpoint(fs); err != nil {
		return err
	}
	if command == "credential" && local.ValidatePrivateFileDestination(c.output) != nil {
		return errors.New("private output path required")
	}
	if (command == "result" || command == "cards" || command == "card" || command == "transitions") && !validOutputFormat(c.format) {
		return errors.New("invalid --format (expected json or text)")
	}
	if local.Endpoint(c.endpoint) != nil {
		return errors.New("invalid loopback endpoint")
	}
	if c.agentFile != "" && c.token != "" {
		return errors.New("choose one credential")
	}
	if c.clearDependsOnSet && c.dependsOnSet {
		return errors.New("cannot combine --clear-depends-on with --depends-on")
	}
	if c.clearDependsOn {
		c.body["depends_on"] = []string{}
	}
	return nil
}

var requestSubcommandHandlers = map[string]func([]string, io.Writer, io.Writer) int{
	"close-external":         runRequestCloseExternal,
	"external-completion":    runRequestExternalCompletion,
	"events":                 requestEventsCommand,
	"watch":                  requestWatchCommand,
	"event-deliveries":       requestEventDeliveriesCommand,
	"confirm-event-delivery": requestConfirmEventDeliveryCommand,
	"delivery-policy":        runRequestsDeliveryPolicy,
	"deliveries":             runRequestsDeliveries,
	"delivery":               runRequestsDeliveryShow,
	"delivery-resolve":       runRequestsDeliveryResolve,
	"plan":                   runRequestPlan,
	"save-plan":              runRequestSavePlan,
	"proposals":              runRequestProposals,
	"plan-decision":          runRequestPlanDecision,
	"research-retry":         runRequestResearchRetry,
	"plan-reapproval":        runRequestPlanReapproval,
	"tech-ops":               runRequestTechOps,
}

func requests(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return resultFail(errOut, "requests", 2, requestsUsage)
	}
	command := args[0]
	if command == "--help" || command == "-h" {
		return printOutput(out, requestsUsage)
	}
	if fn, ok := requestSubcommandHandlers[command]; ok {
		return fn(args[1:], out, errOut)
	}
	return runRequestSpec(command, args[1:], out, errOut)
}

func runRequestSpec(command string, args []string, out, errOut io.Writer) int {
	spec, ok := requestCommands[command]
	if !ok {
		return resultFail(errOut, "requests", 2, requestsUsage)
	}
	fs, c := requestFlags(command, spec, errOut)
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return 2
	}
	if err := c.validateOptions(command, fs); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	client, err := c.client()
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	defer closeResultClient(client)
	if command == "submit-candidate" {
		client.allowAccepted = true
	}
	switch command {
	case "create", "start", "move", "close", "request-review", "review-continue", "review-pause", "review-resume", "run-checks", "follow-up", "chain":
		client.client.Timeout = app.WorkspaceTimeout + 10*time.Second
	}
	if err = c.prepare(); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	var body any
	if c.method == "POST" {
		body = c.body
	}
	var data json.RawMessage
	if err = client.request(c.method, c.path, c.key, body, &data); err != nil {
		var status resultHTTPStatus
		if errors.As(err, &status) {
			return resultFail(errOut, "requests", 1, fmt.Sprintf("API rejected operation (HTTP %d)", status))
		}
		return resultFail(errOut, "requests", 1, err.Error())
	}
	if command == "credential" {
		if err := local.WritePrivateFile(c.output, data, false); err != nil {
			return resultFail(errOut, "requests", 1, "unable to publish assignment credential")
		}
		return printOutput(out, "assignment credential written")
	}
	if c.method == "POST" || c.method == "DELETE" {
		cardScoped := c.optionalCard != nil && *c.optionalCard != ""
		return printRequestPostReceipt(command, cardScoped, data, c.key, out, errOut)
	}
	if c.format == outputFormatText {
		return printRequestTextOutput(command, data, out, errOut)
	}
	return printOutput(out, string(data))
}

func printRequestPostReceipt(command string, cardScoped bool, data json.RawMessage, key string, out, errOut io.Writer) int {
	if code, handled := printReviewMutationReceipt(command, data, key, out, errOut); handled {
		return code
	}
	if command == "follow-up" {
		var fu domain.FollowUpCreateResult
		if err := json.Unmarshal(data, &fu); err != nil || !validCanonicalID(fu.Request.ID) {
			return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
		}
		return printCommittedResult(out, errOut, "requests", string(data), fu.Request.ID, key)
	}
	if command == "run-checks" {
		return printRunChecksReceipt(cardScoped, data, key, out, errOut)
	}
	var record struct{ ID string }
	if err := json.Unmarshal(data, &record); err != nil || !validCanonicalID(record.ID) {
		return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "requests", string(data), record.ID, key)
}

func printRunChecksReceipt(cardScoped bool, data json.RawMessage, key string, out, errOut io.Writer) int {
	if cardScoped {
		var runs []domain.CardAcceptanceRun
		if err := json.Unmarshal(data, &runs); err != nil || len(runs) == 0 {
			return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
		}
		for _, r := range runs {
			if !validCanonicalID(r.ID) || !validCanonicalID(r.RequestID) || !validCanonicalID(r.CardID) || r.ResultVersion < 1 {
				return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
			}
		}
		return printCommittedResult(out, errOut, "requests", string(data), runs[0].ID, key)
	}
	var runs []struct {
		ID         string `json:"id"`
		RunGroupID string `json:"run_group_id"`
	}
	if err := json.Unmarshal(data, &runs); err != nil || len(runs) == 0 || !validCanonicalID(runs[0].RunGroupID) {
		return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	for _, r := range runs {
		if !validCanonicalID(r.ID) {
			return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
		}
	}
	return printCommittedResult(out, errOut, "requests", string(data), runs[0].RunGroupID, key)
}

func printReviewMutationReceipt(command string, data json.RawMessage, key string, out, errOut io.Writer) (int, bool) {
	switch command {
	case "review-continue":
		var cont domain.RequestReviewContinueResult
		if err := json.Unmarshal(data, &cont); err != nil || !validCanonicalID(cont.Grant.ID) || !validCanonicalID(cont.Review.ID) {
			return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key), true
		}
		return printCommittedResult(out, errOut, "requests", string(data), cont.Review.ID, key), true
	case "review-pause":
		var paused domain.RequestReviewPauseResult
		if err := json.Unmarshal(data, &paused); err != nil || !validCanonicalID(paused.Pause.PauseID) {
			return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key), true
		}
		return printCommittedResult(out, errOut, "requests", string(data), paused.Pause.PauseID, key), true
	case "review-resume":
		var cleared domain.RequestReviewPauseClearResult
		if err := json.Unmarshal(data, &cleared); err != nil || !cleared.Cleared || !validCanonicalID(cleared.PauseID) {
			return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key), true
		}
		return printCommittedResult(out, errOut, "requests", string(data), cleared.PauseID, key), true
	case "review-repeat-clear":
		var cleared domain.CardReviewRepeatClearResult
		if err := json.Unmarshal(data, &cleared); err != nil || !cleared.Cleared || !validCanonicalID(cleared.Stop.StopID) {
			return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key), true
		}
		return printCommittedResult(out, errOut, "requests", string(data), cleared.Stop.StopID, key), true
	default:
		return 0, false
	}
}

func parseCLIAcceptanceCheckSpec(raw string) (domain.AcceptanceCheckSpec, error) {
	parts := strings.Split(raw, ":")
	if len(parts) != 3 {
		return domain.AcceptanceCheckSpec{}, errors.New("expected --check ID:KIND:PROFILE (kind: artifact|integration|browser)")
	}
	spec := domain.AcceptanceCheckSpec{
		ID:      strings.TrimSpace(parts[0]),
		Kind:    domain.AcceptanceCheckKind(strings.TrimSpace(parts[1])),
		Source:  domain.AcceptanceCheckSourceTrustedVerifier,
		Profile: strings.TrimSpace(parts[2]),
	}
	validated, err := domain.ValidateAcceptanceCheckSpecs([]domain.AcceptanceCheckSpec{spec})
	if err != nil || len(validated) != 1 {
		return domain.AcceptanceCheckSpec{}, err
	}
	return validated[0], nil
}

func decodeStrictRequestJSON(data []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil || dec.Decode(new(any)) != io.EOF {
		return errors.New("invalid API response")
	}
	return nil
}

func printRequestTextOutput(command string, data json.RawMessage, out, errOut io.Writer) int {
	switch command {
	case "result":
		var outcome domain.RequestOutcome
		if err := decodeOutcomeJSON(data, &outcome); err != nil {
			return resultFail(errOut, "requests", 1, "invalid API response")
		}
		return printOutput(out, formatRequestOutcomeText(&outcome))
	case "card":
		var card domain.RequestCard
		if err := decodeStrictRequestJSON(data, &card); err != nil || !validCanonicalID(card.ID) {
			return resultFail(errOut, "requests", 1, "invalid API response")
		}
		return printOutput(out, formatRequestCardText(card))
	case "cards":
		var page struct {
			Items     []domain.RequestCard `json:"items"`
			NextAfter *int64               `json:"next_after"`
		}
		if err := decodeStrictRequestJSON(data, &page); err != nil || page.Items == nil || page.NextAfter == nil || *page.NextAfter < 0 {
			return resultFail(errOut, "requests", 1, "invalid API response")
		}
		for _, c := range page.Items {
			if !validCanonicalID(c.ID) {
				return resultFail(errOut, "requests", 1, "invalid API response")
			}
		}
		return printOutput(out, formatRequestCardsPageText(page.Items, *page.NextAfter))
	case "transitions":
		var page struct {
			Items     []domain.CardTransition `json:"items"`
			NextAfter *int64                  `json:"next_after"`
		}
		if err := decodeStrictRequestJSON(data, &page); err != nil || page.Items == nil || page.NextAfter == nil || *page.NextAfter < 0 {
			return resultFail(errOut, "requests", 1, "invalid API response")
		}
		return printOutput(out, formatCardTransitionsPageText(page.Items, *page.NextAfter))
	default:
		return printOutput(out, string(data))
	}
}

func formatRequestCardText(c domain.RequestCard) string {
	lines := []string{
		fmt.Sprintf("Card: %s (v%d)", sanitizeOutcomeInline(c.ID), c.Version),
		"Title: " + sanitizeOutcomeInline(c.Title),
		"State: " + sanitizeOutcomeInline(c.State),
	}
	if c.Consultation != "" {
		lines = append(lines, "Consultation: "+sanitizeOutcomeInline(c.Consultation))
	}
	if c.ReviewStatus != "" {
		lines = append(lines, "Review status: "+sanitizeOutcomeInline(c.ReviewStatus))
	}
	if c.ReviewRound > 0 {
		lines = append(lines, fmt.Sprintf("Review round: %d", c.ReviewRound))
	}
	if c.Revision != "" {
		lines = append(lines, "Revision: "+sanitizeOutcomeInline(c.Revision))
	}
	if c.Acceptance != nil {
		lines = append(lines, fmt.Sprintf("Acceptance: v%d rev=%s by=%s at=%s",
			c.Acceptance.Version,
			sanitizeOutcomeInline(c.Acceptance.Revision),
			sanitizeOutcomeInline(c.Acceptance.Author),
			sanitizeOutcomeInline(c.Acceptance.AcceptedAt),
		))
		if reason := sanitizeOutcomeInline(c.Acceptance.Reason); reason != "" {
			lines = append(lines, "Acceptance reason: "+reason)
		}
		if len(c.Acceptance.Dependencies) > 0 {
			deps := make([]string, len(c.Acceptance.Dependencies))
			for i, d := range c.Acceptance.Dependencies {
				deps[i] = fmt.Sprintf("%s@v%d:%s", sanitizeOutcomeInline(d.CardID), d.Version, sanitizeOutcomeInline(d.Revision))
			}
			lines = append(lines, "Accepted dependencies: "+strings.Join(deps, ", "))
		}
	}
	if len(c.DependsOn) > 0 {
		deps := make([]string, len(c.DependsOn))
		for i, dep := range c.DependsOn {
			deps[i] = sanitizeOutcomeInline(dep)
		}
		lines = append(lines, "Depends on: "+strings.Join(deps, ", "))
	}
	if c.DependenciesReady != nil {
		if *c.DependenciesReady {
			lines = append(lines, "Dependencies ready: yes")
		} else {
			lines = append(lines, "Dependencies ready: no")
		}
	}
	if len(c.UnsatisfiedDependencies) > 0 {
		unsat := make([]string, len(c.UnsatisfiedDependencies))
		for i, dep := range c.UnsatisfiedDependencies {
			unsat[i] = sanitizeOutcomeInline(dep)
		}
		lines = append(lines, "Unsatisfied dependencies: "+strings.Join(unsat, ", "))
	}
	return strings.Join(lines, "\n")
}

func formatRequestCardsPageText(cards []domain.RequestCard, nextAfter int64) string {
	if len(cards) == 0 {
		return "No cards."
	}
	lines := make([]string, 0, len(cards)+1)
	for _, c := range cards {
		parts := []string{
			sanitizeOutcomeInline(c.ID),
			fmt.Sprintf("v%d", c.Version),
			"state=" + sanitizeOutcomeInline(c.State),
		}
		if c.Consultation != "" {
			parts = append(parts, "consultation="+sanitizeOutcomeInline(c.Consultation))
		}
		if c.ReviewStatus != "" {
			parts = append(parts, "review_status="+sanitizeOutcomeInline(c.ReviewStatus))
		}
		if c.ReviewRound > 0 {
			parts = append(parts, fmt.Sprintf("round=%d", c.ReviewRound))
		}
		if c.Acceptance != nil {
			parts = append(parts, fmt.Sprintf("accepted=v%d:%s", c.Acceptance.Version, sanitizeOutcomeInline(c.Acceptance.Revision)))
		}
		if c.DependenciesReady != nil && (len(c.DependsOn) > 0 || !*c.DependenciesReady) {
			parts = append(parts, fmt.Sprintf("deps_ready=%t", *c.DependenciesReady))
		}
		if len(c.UnsatisfiedDependencies) > 0 {
			unsat := make([]string, len(c.UnsatisfiedDependencies))
			for i, dep := range c.UnsatisfiedDependencies {
				unsat[i] = sanitizeOutcomeInline(dep)
			}
			parts = append(parts, "unsatisfied_deps="+strings.Join(unsat, ","))
		}
		if c.Revision != "" {
			parts = append(parts, "rev="+sanitizeOutcomeInline(c.Revision))
		}
		if title := sanitizeOutcomeInline(c.Title); title != "" {
			parts = append(parts, "title="+title)
		}
		lines = append(lines, strings.Join(parts, " "))
	}
	if nextAfter > 0 {
		lines = append(lines, fmt.Sprintf("next_after=%d", nextAfter))
	}
	return strings.Join(lines, "\n")
}

func formatCardTransitionsPageText(transitions []domain.CardTransition, nextAfter int64) string {
	if len(transitions) == 0 {
		return "No transitions."
	}
	lines := make([]string, 0, len(transitions)+1)
	for _, tr := range transitions {
		parts := []string{
			fmt.Sprintf("v%d", tr.Version),
			sanitizeOutcomeInline(tr.From) + "->" + sanitizeOutcomeInline(tr.To),
		}
		if tr.Action != "" {
			parts = append(parts, "action="+sanitizeOutcomeInline(tr.Action))
		}
		parts = append(parts, "by="+sanitizeOutcomeInline(tr.Author))
		if tr.Revision != "" {
			parts = append(parts, "rev="+sanitizeOutcomeInline(tr.Revision))
		}
		if reason := sanitizeOutcomeInline(tr.Reason); reason != "" {
			parts = append(parts, "reason="+reason)
		}
		if tr.CreatedAt != "" {
			parts = append(parts, "at="+sanitizeOutcomeInline(tr.CreatedAt))
		}
		lines = append(lines, strings.Join(parts, " "))
	}
	if nextAfter > 0 {
		lines = append(lines, fmt.Sprintf("next_after=%d", nextAfter))
	}
	return strings.Join(lines, "\n")
}
