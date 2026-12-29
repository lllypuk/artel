package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const (
	deliveryGroupClientTimeout       = app.WorkspaceTimeout + 10*time.Second
	deliveryGroupVerifyClientTimeout = app.DeliveryGroupVerifyTimeout + 15*time.Second
)

const projectDeliveryGroupingPolicyUsage = `Usage: artelctl projects delivery-grouping-policy <show|set> [flags]

Commands:
  show  Inspect owner-configured project PR grouping mode bounds via GET /v1/projects/{id}/delivery-grouping-policy (--project UUID)
  set   Update allowed PR grouping modes and default mode via PUT /v1/projects/{id}/delivery-grouping-policy (--project UUID, --expected-version N, --default-mode single_pr|separate_prs|auto, --allowed-mode ...)

Notes:
  - Owner-only: requires owner credential (--token-file / ARTEL_TOKEN_FILE); agent grants (--agent-file or ARTEL_REQUEST_CREDENTIAL_FILE) are rejected.
  - Grouping policy controls PR grouping modes only; external delivery permissions remain governed by projects delivery-policy (local-only by default).`

const deliveryGroupsUsage = `Usage: artelctl delivery-groups <create|list|show|git|decision-packet|decide|decide-import|prepare|unit|verify|deliver|delivery|resolve|reconcile> [flags]

Commands:
  create           Create an explicit PR delivery group for one project via POST /acp/v1/projects/{project}/delivery-groups (--goal-id without --request, or explicit --request list)
  list             List delivery groups for one project via GET /acp/v1/projects/{project}/delivery-groups
  show             Inspect live delivery group state, Git drift, checks, merge order, SHAs, and confirmed links (--format json|text)
  git              Inspect read-only live Git target and delivery branch drift via GET /acp/v1/delivery-groups/{group}/git
  decision-packet  Export a credential-free, digest-bound task packet for an isolated agent to decide an auto-mode group
  decide           Record an explicit owner grouping decision for an auto-mode group via POST /acp/v1/delivery-groups/{group}/decision
  decide-import    Import an isolated agent's structured decision response via POST /acp/v1/delivery-groups/{group}/decision/import
  prepare          Run isolated local Git preparation for a group or one unit (--unit UUID, --expected-version N, [--resolved-revision SHA])
  unit             Inspect live state and Git drift of one PR unit via GET /acp/v1/delivery-groups/{group}/units/{unit}
  verify           Trigger trusted daemon-side unit verification via POST /acp/v1/delivery-groups/{group}/units/{unit}/verify (accepts no client success flags)
  deliver          Run delivery gate for a group or one unit (fails closed in local-only mode without an external target)
  delivery         Inspect one durable unit delivery record, attempts, and recovery guide
  resolve          Manually reconcile an unknown unit delivery outcome (confirm_succeeded|confirm_not_applied)
  reconcile        Run read-only inspector reconciliation for unknown unit deliveries in a group

Notes:
  - Owner-only: requires owner credential (--token-file / ARTEL_TOKEN_FILE); agent grants (--agent-file or ARTEL_REQUEST_CREDENTIAL_FILE) are never accepted and never fall back to XDG owner tokens.
  - Output is machine-readable JSON on stdout by default (show also supports --format text).
  - Run "artelctl delivery-groups COMMAND --help" for command flags.`

type stringSliceFlag []string

func (f *stringSliceFlag) String() string { return strings.Join(*f, ",") }
func (f *stringSliceFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

type deliveryGroupCLIOptions struct {
	endpoint         string
	tokenPath        string
	projectID        string
	groupID          string
	unitID           string
	deliveryID       string
	requestKey       string
	expectedVersion  int64
	hasExpectedVer   bool
	defaultMode      string
	allowedModes     stringSliceFlag
	selectionKind    string
	goalID           string
	goal             string
	requestedMode    string
	targetBranch     string
	memberRequests   stringSliceFlag
	memberDeps       stringSliceFlag
	decidedBy        string
	strategy         string
	explanation      string
	partitionUnits   stringSliceFlag
	outputFile       string
	responseFile     string
	resolvedRevision string
	action           string
	baseRevision     string
	assembledRev     string
	resolution       string
	reason           string
	externalRef      string
	format           string
	after            int64
	limit            int
}

func runProjectsDeliveryGroupingPolicy(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return projectsFail(errOut, 2, projectDeliveryGroupingPolicyUsage)
	}
	switch args[0] {
	case "--help", "-h":
		return printOutput(out, projectDeliveryGroupingPolicyUsage)
	case "show":
		return runProjectGroupingPolicyShow(args[1:], out, errOut)
	case "set":
		return runProjectGroupingPolicySet(args[1:], out, errOut)
	default:
		return projectsFail(errOut, 2, projectDeliveryGroupingPolicyUsage)
	}
}

func deliveryGroupsCmd(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return deliveryGroupFail(errOut, 2, deliveryGroupsUsage)
	}
	switch args[0] {
	case "--help", "-h":
		return printOutput(out, deliveryGroupsUsage)
	case "create":
		return runDeliveryGroupCreate(args[1:], out, errOut)
	case "list":
		return runDeliveryGroupList(args[1:], out, errOut)
	case "show":
		return runDeliveryGroupShow(args[1:], out, errOut)
	case "git":
		return runDeliveryGroupGit(args[1:], out, errOut)
	case "decision-packet":
		return runDeliveryGroupDecisionPacket(args[1:], out, errOut)
	case "decide":
		return runDeliveryGroupDecide(args[1:], out, errOut)
	case "decide-import":
		return runDeliveryGroupDecideImport(args[1:], out, errOut)
	case "prepare":
		return runDeliveryGroupPrepare(args[1:], out, errOut)
	case "unit":
		return runDeliveryGroupUnitShow(args[1:], out, errOut)
	case "verify":
		return runDeliveryGroupUnitVerify(args[1:], out, errOut)
	case "deliver":
		return runDeliveryGroupDeliver(args[1:], out, errOut)
	case "delivery":
		return runDeliveryGroupDeliveryShow(args[1:], out, errOut)
	case "resolve":
		return runDeliveryGroupDeliveryResolve(args[1:], out, errOut)
	case "reconcile":
		return runDeliveryGroupReconcile(args[1:], out, errOut)
	default:
		return deliveryGroupFail(errOut, 2, deliveryGroupsUsage)
	}
}

func deliveryGroupFail(errOut io.Writer, code int, message string) int {
	return resultFail(errOut, "delivery-groups", code, message)
}

var deliveryGroupDefaultEndpoint = ""

func defaultDeliveryGroupEndpoint() string {
	if envEndpoint := strings.TrimSpace(os.Getenv("ARTEL_ENDPOINT")); envEndpoint != "" {
		return envEndpoint
	}
	return deliveryGroupDefaultEndpoint
}

func newDeliveryGroupFlagSet(prefix string, opts *deliveryGroupCLIOptions, usageDesc string) *flag.FlagSet {
	fs := flag.NewFlagSet(prefix, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.endpoint, "endpoint", defaultDeliveryGroupEndpoint(), "local daemon URL (defaults to ARTEL_ENDPOINT or local discovery)")
	fs.StringVar(&opts.tokenPath, "token-file", "", "private owner credential (defaults to ARTEL_TOKEN_FILE or XDG owner token)")
	_ = fs.Bool("json", false, "JSON output (default)")
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintf(w, "Usage: %s [flags]\n", prefix)
		_, _ = fmt.Fprintln(w, usageDesc)
		fs.PrintDefaults()
	}
	return fs
}

func parseDeliveryGroupFlags(fs *flag.FlagSet, args []string, opts *deliveryGroupCLIOptions, out io.Writer) (helpShown bool, errMsg string) {
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(out)
		fs.Usage()
		return true, ""
	} else if err != nil || fs.NArg() != 0 {
		return false, "invalid options"
	}
	var emptyEndpoint bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "expected-version":
			opts.hasExpectedVer = true
		case "endpoint":
			emptyEndpoint = opts.endpoint == ""
		}
	})
	if strings.TrimSpace(os.Getenv("ARTEL_REQUEST_CREDENTIAL_FILE")) != "" {
		return false, "owner credential required; ARTEL_REQUEST_CREDENTIAL_FILE is not permitted for delivery group commands"
	}
	if emptyEndpoint || local.Endpoint(opts.endpoint) != nil {
		return false, "invalid loopback endpoint"
	}
	return false, ""
}

func loadDeliveryGroupOwnerToken(tokenPath string) (string, error) {
	if strings.TrimSpace(os.Getenv("ARTEL_REQUEST_CREDENTIAL_FILE")) != "" {
		return "", errors.New("owner credential required; ARTEL_REQUEST_CREDENTIAL_FILE is not permitted")
	}
	if strings.TrimSpace(tokenPath) == "" {
		if envToken := strings.TrimSpace(os.Getenv("ARTEL_TOKEN_FILE")); envToken != "" {
			tokenPath = envToken
		}
	}
	return loadOwnerProjectToken(tokenPath)
}

func runProjectGroupingPolicyShow(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl projects delivery-grouping-policy show",
		&opts,
		"Owner-only: inspect declared project PR grouping mode bounds.",
	)
	fs.StringVar(&opts.projectID, "project", "", "project UUID (required)")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return projectsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.projectID) {
		return projectsFail(errOut, 2, "valid --project UUID required")
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return projectsFail(errOut, 1, err.Error())
	}
	var policy domain.ProjectDeliveryGroupingPolicy
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/v1/projects/"+opts.projectID+"/delivery-grouping-policy", "", projectDefaultClientTimeout, nil, &policy)
	if err != nil {
		return projectsFail(errOut, 1, formatProjectError(err, "", false))
	}
	if policy.ProjectID != opts.projectID || len(policy.AllowedModes) == 0 || policy.RuntimeDeliveryScope != domain.RuntimeDeliveryScopeLocal {
		return projectsFail(errOut, 1, "invalid API response")
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func runProjectGroupingPolicySet(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl projects delivery-grouping-policy set",
		&opts,
		"Owner-only: update project allowed PR grouping modes and default mode.",
	)
	fs.StringVar(&opts.projectID, "project", "", "project UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", -1, "current policy version (0 when unset)")
	fs.StringVar(&opts.defaultMode, "default-mode", "", "default grouping mode (single_pr|separate_prs|auto)")
	fs.Var(&opts.allowedModes, "allowed-mode", "allowed grouping mode (repeatable: single_pr|separate_prs|auto)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return projectsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.projectID) {
		return projectsFail(errOut, 2, "valid --project UUID required")
	}
	if !opts.hasExpectedVer || opts.expectedVersion < 0 {
		return projectsFail(errOut, 2, "non-negative --expected-version required")
	}
	modes := make([]domain.DeliveryGroupingMode, 0, len(opts.allowedModes))
	for _, rawMode := range opts.allowedModes {
		modes = append(modes, domain.DeliveryGroupingMode(rawMode))
	}
	allowed, err := domain.NormalizeAllowedGroupingModes(modes)
	if err != nil {
		return projectsFail(errOut, 2, err.Error())
	}
	defaultMode := domain.DeliveryGroupingMode(opts.defaultMode)
	if !domain.ValidDeliveryGroupingMode(defaultMode) {
		return projectsFail(errOut, 2, "valid --default-mode required (single_pr|separate_prs|auto)")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return projectsFail(errOut, 2, err.Error())
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return projectsFail(errOut, 1, err.Error())
	}
	payload := store.SetProjectDeliveryGroupingPolicyInput{
		ExpectedVersion: opts.expectedVersion,
		DefaultMode:     defaultMode,
		AllowedModes:    allowed,
	}
	var policy domain.ProjectDeliveryGroupingPolicy
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPut, "/v1/projects/"+opts.projectID+"/delivery-grouping-policy", key, projectDefaultClientTimeout, payload, &policy)
	if err != nil {
		return projectsFail(errOut, 1, formatProjectError(err, key, false))
	}
	if policy.ProjectID != opts.projectID || policy.Version < 1 {
		return projectsFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "projects", strings.TrimSpace(string(raw)), policy.ProjectID, key)
}

func runDeliveryGroupCreate(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl delivery-groups create",
		&opts,
		"Owner-only: create an explicit delivery group bounded by one goal or request list in one project.",
	)
	fs.StringVar(&opts.projectID, "project", "", "project UUID (required)")
	fs.StringVar(&opts.selectionKind, "selection", "", "group boundary kind (goal|request_list)")
	fs.StringVar(&opts.goalID, "goal-id", "", "explicit shared delivery_goal_id selecting project requests without listing --request UUIDs (only with --selection goal)")
	fs.StringVar(&opts.goal, "goal", "", "explicit group goal description (required when --selection goal without --goal-id)")
	fs.StringVar(&opts.requestedMode, "mode", "", "optional mode override within project bounds (single_pr|separate_prs|auto)")
	fs.StringVar(&opts.targetBranch, "target-branch", "", "target Git branch (default main)")
	fs.Var(&opts.memberRequests, "request", "member request UUID (repeatable; optional when --goal-id selects members)")
	fs.Var(&opts.memberDeps, "dep", "dependency REQ_UUID:DEPENDS_ON_UUID within this group (repeatable)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return deliveryGroupFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.projectID) {
		return deliveryGroupFail(errOut, 2, "valid --project UUID required")
	}
	selectionKind, members, err := buildCreateGroupInput(&opts)
	if err != nil {
		return deliveryGroupFail(errOut, 2, err.Error())
	}
	if opts.requestedMode != "" && !domain.ValidDeliveryGroupingMode(domain.DeliveryGroupingMode(opts.requestedMode)) {
		return deliveryGroupFail(errOut, 2, "invalid --mode (expected single_pr, separate_prs, or auto)")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return deliveryGroupFail(errOut, 2, err.Error())
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return deliveryGroupFail(errOut, 1, err.Error())
	}
	payload := map[string]any{
		"selection_kind": selectionKind,
	}
	if opts.goalID != "" {
		payload["goal_id"] = opts.goalID
	}
	if len(members) > 0 {
		payload["members"] = members
	}
	if opts.goal != "" {
		payload["goal"] = opts.goal
	}
	if opts.requestedMode != "" {
		payload["requested_mode"] = opts.requestedMode
	}
	if opts.targetBranch != "" {
		payload["target_branch"] = opts.targetBranch
	}
	var detail domain.DeliveryGroupDetail
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/acp/v1/projects/"+opts.projectID+"/delivery-groups", key, projectDefaultClientTimeout, payload, &detail)
	if err != nil {
		return deliveryGroupFail(errOut, 1, formatProjectError(err, key, false))
	}
	if !validCanonicalID(detail.Group.ID) {
		return deliveryGroupFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "delivery-groups", strings.TrimSpace(string(raw)), detail.Group.ID, key)
}

func buildCreateGroupInput(opts *deliveryGroupCLIOptions) (domain.DeliveryGroupSelectionKind, []domain.DeliveryGroupMemberSpec, error) {
	selection, err := resolveCreateGroupSelection(opts)
	if err != nil {
		return "", nil, err
	}
	if len(opts.memberRequests) == 0 {
		if opts.goalID != "" {
			if len(opts.memberDeps) > 0 {
				return "", nil, errors.New("--dep requires explicit --request UUIDs")
			}
			return selection, nil, nil
		}
		return "", nil, errors.New("at least one --request UUID is required (or specify --goal-id)")
	}
	members, err := parseCreateGroupMembers(opts.memberRequests, opts.memberDeps)
	if err != nil {
		return "", nil, err
	}
	return selection, members, nil
}

func resolveCreateGroupSelection(opts *deliveryGroupCLIOptions) (domain.DeliveryGroupSelectionKind, error) {
	selection := domain.DeliveryGroupSelectionKind(opts.selectionKind)
	if selection == "" {
		if opts.goalID != "" || strings.TrimSpace(opts.goal) != "" {
			selection = domain.DeliveryGroupSelectionGoal
		} else {
			selection = domain.DeliveryGroupSelectionRequestList
		}
	}
	if !domain.ValidDeliveryGroupSelectionKind(selection) {
		return "", errors.New("invalid --selection (expected goal or request_list)")
	}
	if opts.goalID != "" {
		if selection != domain.DeliveryGroupSelectionGoal {
			return "", errors.New("--goal-id is only allowed when --selection is goal")
		}
		if !domain.ValidDeliveryGoalID(opts.goalID) {
			return "", errors.New("invalid --goal-id")
		}
	}
	if selection == domain.DeliveryGroupSelectionGoal && opts.goalID == "" && strings.TrimSpace(opts.goal) == "" {
		return "", errors.New("--goal-id or --goal is required when --selection is goal")
	}
	return selection, nil
}

func parseCreateGroupMembers(rawRequests, rawDeps []string) ([]domain.DeliveryGroupMemberSpec, error) {
	depsByReq := make(map[string][]string, len(rawRequests))
	for _, rawDep := range rawDeps {
		parts := strings.Split(rawDep, ":")
		if len(parts) != 2 || !validCanonicalID(parts[0]) || !validCanonicalID(parts[1]) {
			return nil, errors.New("invalid --dep (expected REQUEST_UUID:DEPENDS_ON_UUID)")
		}
		depsByReq[parts[0]] = append(depsByReq[parts[0]], parts[1])
	}
	members := make([]domain.DeliveryGroupMemberSpec, 0, len(rawRequests))
	known := make(map[string]bool, len(rawRequests))
	for _, reqID := range rawRequests {
		if !validCanonicalID(reqID) {
			return nil, errors.New("valid canonical UUID required for --request")
		}
		known[reqID] = true
		members = append(members, domain.DeliveryGroupMemberSpec{
			RequestID: reqID,
			DependsOn: depsByReq[reqID],
		})
	}
	for reqID := range depsByReq {
		if !known[reqID] {
			return nil, errors.New("--dep references a request not listed via --request")
		}
	}
	if _, err := domain.ValidateMemberDependencies(members); err != nil {
		return nil, err
	}
	return members, nil
}

func runDeliveryGroupList(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl delivery-groups list",
		&opts,
		"Owner-only: list explicitly defined delivery groups for one project.",
	)
	fs.StringVar(&opts.projectID, "project", "", "project UUID (required)")
	fs.Int64Var(&opts.after, "after", 0, "pagination sequence cursor")
	fs.IntVar(&opts.limit, "limit", 20, "maximum items per page (1..100)")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return deliveryGroupFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.projectID) {
		return deliveryGroupFail(errOut, 2, "valid --project UUID required")
	}
	if opts.after < 0 || opts.limit < 1 || opts.limit > 100 {
		return deliveryGroupFail(errOut, 2, "invalid --after or --limit")
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return deliveryGroupFail(errOut, 1, err.Error())
	}
	q := url.Values{}
	if opts.after > 0 {
		q.Set("after", strconv.FormatInt(opts.after, 10))
	}
	if opts.limit != 20 {
		q.Set("limit", strconv.Itoa(opts.limit))
	}
	path := "/acp/v1/projects/" + opts.projectID + "/delivery-groups"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var page store.DeliveryGroupPage
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, path, "", projectDefaultClientTimeout, nil, &page)
	if err != nil {
		return deliveryGroupFail(errOut, 1, formatProjectError(err, "", false))
	}
	if !validCanonicalID(page.InstanceID) || page.Groups == nil {
		return deliveryGroupFail(errOut, 1, "invalid API response")
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func runDeliveryGroupShow(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl delivery-groups show",
		&opts,
		"Owner-only: inspect live delivery group state, Git drift, checks, merge order, SHAs, and confirmed links.",
	)
	fs.StringVar(&opts.groupID, "group", "", "delivery group UUID (required)")
	fs.StringVar(&opts.format, "format", outputFormatJSON, "output format (json|text)")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return deliveryGroupFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.groupID) {
		return deliveryGroupFail(errOut, 2, "valid --group UUID required")
	}
	if !validOutputFormat(opts.format) {
		return deliveryGroupFail(errOut, 2, "invalid --format (expected json or text)")
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return deliveryGroupFail(errOut, 1, err.Error())
	}
	var detail domain.DeliveryGroupDetail
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/acp/v1/delivery-groups/"+opts.groupID, "", deliveryGroupClientTimeout, nil, &detail)
	if err != nil {
		return deliveryGroupFail(errOut, 1, formatProjectError(err, "", false))
	}
	if detail.Group.ID != opts.groupID {
		return deliveryGroupFail(errOut, 1, "invalid API response")
	}
	if opts.format == outputFormatText {
		return printOutput(out, formatDeliveryGroupText(detail))
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func runDeliveryGroupGit(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl delivery-groups git",
		&opts,
		"Owner-only: inspect live Git target and delivery branch drift for a delivery group.",
	)
	fs.StringVar(&opts.groupID, "group", "", "delivery group UUID (required)")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return deliveryGroupFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.groupID) {
		return deliveryGroupFail(errOut, 2, "valid --group UUID required")
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return deliveryGroupFail(errOut, 1, err.Error())
	}
	var insp app.DeliveryGroupGitInspection
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/acp/v1/delivery-groups/"+opts.groupID+"/git", "", deliveryGroupClientTimeout, nil, &insp)
	if err != nil {
		return deliveryGroupFail(errOut, 1, formatProjectError(err, "", false))
	}
	if insp.GroupID != opts.groupID || insp.Units == nil {
		return deliveryGroupFail(errOut, 1, "invalid API response")
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func runDeliveryGroupDecisionPacket(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl delivery-groups decision-packet",
		&opts,
		"Owner-only: export a credential-free, digest-bound task packet for an isolated agent to decide an auto-mode delivery group.",
	)
	fs.StringVar(&opts.groupID, "group", "", "delivery group UUID (required)")
	fs.StringVar(&opts.outputFile, "output", "", "optional new private file path in a 0700 directory (mode 0600, never overwrites existing files or symlinks)")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return deliveryGroupFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.groupID) {
		return deliveryGroupFail(errOut, 2, "valid --group UUID required")
	}
	if opts.outputFile != "" {
		if err := local.ValidatePrivateFileDestination(opts.outputFile); err != nil {
			return deliveryGroupFail(errOut, 2, "private output path required (absolute path in 0700 directory without symlinks)")
		}
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return deliveryGroupFail(errOut, 1, err.Error())
	}
	var packet domain.DeliveryGroupDecisionPacket
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/acp/v1/delivery-groups/"+opts.groupID+"/decision-packet", "", deliveryGroupClientTimeout, nil, &packet)
	if err != nil {
		return deliveryGroupFail(errOut, 1, formatProjectError(err, "", false))
	}
	if packet.GroupID != opts.groupID || packet.SchemaVersion != domain.DeliveryGroupDecisionPacketSchema || len(packet.PacketDigest) != 64 {
		return deliveryGroupFail(errOut, 1, "invalid API response")
	}
	trimmed := strings.TrimSpace(string(raw))
	if opts.outputFile != "" {
		if err := local.WritePrivateFile(opts.outputFile, append([]byte(trimmed), '\n'), false); err != nil {
			return deliveryGroupFail(errOut, 1, "cannot publish private decision packet file")
		}
	}
	return printOutput(out, trimmed)
}

func runDeliveryGroupDecideImport(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl delivery-groups decide-import",
		&opts,
		"Owner-only: import an isolated agent's structured grouping decision response bound to an exported decision packet.",
	)
	fs.StringVar(&opts.groupID, "group", "", "delivery group UUID (required)")
	fs.StringVar(&opts.responseFile, "file", "", "path to the agent decision response JSON file (required)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return deliveryGroupFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.groupID) {
		return deliveryGroupFail(errOut, 2, "valid --group UUID required")
	}
	if strings.TrimSpace(opts.responseFile) == "" {
		return deliveryGroupFail(errOut, 2, "--file is required")
	}
	resp, err := readAgentDecisionResponseFile(opts.responseFile, opts.groupID)
	if err != nil {
		return deliveryGroupFail(errOut, 2, err.Error())
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return deliveryGroupFail(errOut, 2, err.Error())
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return deliveryGroupFail(errOut, 1, err.Error())
	}
	var detail domain.DeliveryGroupDetail
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/acp/v1/delivery-groups/"+opts.groupID+"/decision/import", key, deliveryGroupClientTimeout, resp, &detail)
	if err != nil {
		return deliveryGroupFail(errOut, 1, formatProjectError(err, key, false))
	}
	if detail.Group.ID != opts.groupID {
		return deliveryGroupFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "delivery-groups", strings.TrimSpace(string(raw)), detail.Group.ID, key)
}

func readAgentDecisionResponseFile(path, groupID string) (domain.DeliveryGroupDecisionResponse, error) {
	// #nosec G304 -- Owner explicitly provides the local agent decision response file path.
	data, err := os.ReadFile(path)
	if err != nil {
		return domain.DeliveryGroupDecisionResponse{}, errors.New("cannot read agent decision response file")
	}
	if len(data) == 0 || len(data) > 256*1024 {
		return domain.DeliveryGroupDecisionResponse{}, errors.New("agent decision response file is empty or exceeds limit")
	}
	var resp domain.DeliveryGroupDecisionResponse
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&resp); err != nil || dec.Decode(new(any)) != io.EOF {
		return domain.DeliveryGroupDecisionResponse{}, errors.New("invalid agent decision response JSON")
	}
	if resp.SchemaVersion != domain.DeliveryGroupDecisionResponseSchema {
		return domain.DeliveryGroupDecisionResponse{}, errors.New("unsupported agent decision response schema_version")
	}
	if resp.GroupID != groupID {
		return domain.DeliveryGroupDecisionResponse{}, errors.New("agent decision response group_id does not match --group")
	}
	if strings.TrimSpace(resp.AgentLabel) == "" || strings.TrimSpace(resp.Explanation) == "" || !domain.ValidDeliveryGroupingStrategy(resp.Strategy) {
		return domain.DeliveryGroupDecisionResponse{}, errors.New("incomplete agent decision response (agent_label, strategy, explanation required)")
	}
	return resp, nil
}

func runDeliveryGroupDecide(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl delivery-groups decide",
		&opts,
		"Owner-only: record an explicit owner grouping decision for an auto-mode group (use decision-packet + decide-import for agent decisions).",
	)
	fs.StringVar(&opts.groupID, "group", "", "delivery group UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "current group version (required)")
	fs.StringVar(&opts.decidedBy, "decided-by", string(domain.DeliveryDecisionSourceOwner), "decision source (owner only; use decision-packet + decide-import for agent decisions)")
	fs.StringVar(&opts.strategy, "strategy", "", "resolved grouping strategy (single_pr|separate_prs|partitioned)")
	fs.StringVar(&opts.explanation, "explanation", "", "mandatory explanation of the grouping decision")
	fs.Var(&opts.partitionUnits, "unit", "explicit unit partition [KEY=]REQ1,REQ2,... (repeatable, only for --strategy partitioned)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return deliveryGroupFail(errOut, 2, msg)
	}
	payload, err := buildDecisionPayload(&opts)
	if err != nil {
		return deliveryGroupFail(errOut, 2, err.Error())
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return deliveryGroupFail(errOut, 2, err.Error())
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return deliveryGroupFail(errOut, 1, err.Error())
	}
	var detail domain.DeliveryGroupDetail
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/acp/v1/delivery-groups/"+opts.groupID+"/decision", key, projectDefaultClientTimeout, payload, &detail)
	if err != nil {
		return deliveryGroupFail(errOut, 1, formatProjectError(err, key, false))
	}
	if detail.Group.ID != opts.groupID {
		return deliveryGroupFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "delivery-groups", strings.TrimSpace(string(raw)), detail.Group.ID, key)
}

func buildDecisionPayload(opts *deliveryGroupCLIOptions) (store.RecordDeliveryGroupDecisionInput, error) {
	if !validCanonicalID(opts.groupID) {
		return store.RecordDeliveryGroupDecisionInput{}, errors.New("valid --group UUID required")
	}
	if !opts.hasExpectedVer || opts.expectedVersion < 1 {
		return store.RecordDeliveryGroupDecisionInput{}, errors.New("positive --expected-version required")
	}
	decidedBy := domain.DeliveryDecisionSource(opts.decidedBy)
	if decidedBy != domain.DeliveryDecisionSourceOwner {
		return store.RecordDeliveryGroupDecisionInput{}, errors.New("decide records owner decisions only; use decision-packet and decide-import for agent decisions")
	}
	strategy := domain.DeliveryGroupingStrategy(opts.strategy)
	if !domain.ValidDeliveryGroupingStrategy(strategy) {
		return store.RecordDeliveryGroupDecisionInput{}, errors.New("valid --strategy required (single_pr|separate_prs|partitioned)")
	}
	if strings.TrimSpace(opts.explanation) == "" {
		return store.RecordDeliveryGroupDecisionInput{}, errors.New("non-empty --explanation is required")
	}
	units, err := parsePartitionUnits(strategy, opts.partitionUnits)
	if err != nil {
		return store.RecordDeliveryGroupDecisionInput{}, err
	}
	return store.RecordDeliveryGroupDecisionInput{
		ExpectedVersion: opts.expectedVersion,
		DecidedBy:       decidedBy,
		Strategy:        strategy,
		Explanation:     opts.explanation,
		Units:           units,
	}, nil
}

func parsePartitionUnits(strategy domain.DeliveryGroupingStrategy, rawSpecs []string) ([]domain.DeliveryUnitPartitionSpec, error) {
	if len(rawSpecs) == 0 {
		if strategy == domain.DeliveryGroupingStrategyPartitioned {
			return nil, errors.New("--unit is required when --strategy is partitioned")
		}
		return nil, nil
	}
	if strategy != domain.DeliveryGroupingStrategyPartitioned {
		return nil, errors.New("--unit is only allowed when --strategy is partitioned")
	}
	out := make([]domain.DeliveryUnitPartitionSpec, 0, len(rawSpecs))
	for _, spec := range rawSpecs {
		key := ""
		reqPart := spec
		if left, right, hasEq := strings.Cut(spec, "="); hasEq {
			key = strings.TrimSpace(left)
			reqPart = right
		}
		rawIDs := strings.Split(reqPart, ",")
		ids := make([]string, 0, len(rawIDs))
		for _, id := range rawIDs {
			id = strings.TrimSpace(id)
			if !validCanonicalID(id) {
				return nil, errors.New("invalid --unit request UUID")
			}
			ids = append(ids, id)
		}
		out = append(out, domain.DeliveryUnitPartitionSpec{UnitKey: key, RequestIDs: ids})
	}
	return out, nil
}

func runDeliveryGroupPrepare(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl delivery-groups prepare",
		&opts,
		"Owner-only: prepare isolated local Git branches for a group or one unit (with optional --resolved-revision for recorded conflicts).",
	)
	fs.StringVar(&opts.groupID, "group", "", "delivery group UUID (required)")
	fs.StringVar(&opts.unitID, "unit", "", "optional single unit UUID to prepare")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "current unit version (required when --unit is set)")
	fs.StringVar(&opts.resolvedRevision, "resolved-revision", "", "conflict-resolved local commit SHA (only with --unit)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return deliveryGroupFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.groupID) {
		return deliveryGroupFail(errOut, 2, "valid --group UUID required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return deliveryGroupFail(errOut, 2, err.Error())
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return deliveryGroupFail(errOut, 1, err.Error())
	}
	if opts.unitID == "" {
		if opts.hasExpectedVer || opts.resolvedRevision != "" {
			return deliveryGroupFail(errOut, 2, "--expected-version and --resolved-revision require --unit")
		}
		var report app.PrepareDeliveryGroupReport
		raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/acp/v1/delivery-groups/"+opts.groupID+"/prepare", key, deliveryGroupClientTimeout, map[string]any{}, &report)
		if err != nil {
			return deliveryGroupFail(errOut, 1, formatProjectError(err, key, false))
		}
		if report.Group.Group.ID != opts.groupID {
			return deliveryGroupFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
		}
		return printCommittedResult(out, errOut, "delivery-groups", strings.TrimSpace(string(raw)), opts.groupID, key)
	}
	if !validCanonicalID(opts.unitID) {
		return deliveryGroupFail(errOut, 2, "valid --unit UUID required")
	}
	if !opts.hasExpectedVer || opts.expectedVersion < 1 {
		return deliveryGroupFail(errOut, 2, "positive --expected-version required with --unit")
	}
	payload := map[string]any{"expected_version": opts.expectedVersion}
	if opts.resolvedRevision != "" {
		payload["resolved_revision"] = opts.resolvedRevision
	}
	var detail domain.DeliveryUnitDetail
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/acp/v1/delivery-groups/"+opts.groupID+"/units/"+opts.unitID+"/prepare", key, deliveryGroupClientTimeout, payload, &detail)
	if err != nil {
		return deliveryGroupFail(errOut, 1, formatProjectError(err, key, false))
	}
	if detail.Unit.ID != opts.unitID {
		return deliveryGroupFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "delivery-groups", strings.TrimSpace(string(raw)), opts.unitID, key)
}

func runDeliveryGroupUnitShow(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl delivery-groups unit",
		&opts,
		"Owner-only: inspect live state, verification, permissions, deliveries, and Git drift of one PR unit.",
	)
	fs.StringVar(&opts.groupID, "group", "", "delivery group UUID (required)")
	fs.StringVar(&opts.unitID, "unit", "", "delivery unit UUID (required)")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return deliveryGroupFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.groupID) || !validCanonicalID(opts.unitID) {
		return deliveryGroupFail(errOut, 2, "valid --group and --unit UUIDs required")
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return deliveryGroupFail(errOut, 1, err.Error())
	}
	var detail domain.DeliveryUnitDetail
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/acp/v1/delivery-groups/"+opts.groupID+"/units/"+opts.unitID, "", deliveryGroupClientTimeout, nil, &detail)
	if err != nil {
		return deliveryGroupFail(errOut, 1, formatProjectError(err, "", false))
	}
	if detail.Unit.ID != opts.unitID {
		return deliveryGroupFail(errOut, 1, "invalid API response")
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func runDeliveryGroupUnitVerify(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl delivery-groups verify",
		&opts,
		"Owner-only: trigger trusted daemon-side verification for an assembled unit (accepts no client success flags).",
	)
	fs.StringVar(&opts.groupID, "group", "", "delivery group UUID (required)")
	fs.StringVar(&opts.unitID, "unit", "", "delivery unit UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "current unit version (required)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return deliveryGroupFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.groupID) || !validCanonicalID(opts.unitID) {
		return deliveryGroupFail(errOut, 2, "valid --group and --unit UUIDs required")
	}
	if !opts.hasExpectedVer || opts.expectedVersion < 1 {
		return deliveryGroupFail(errOut, 2, "positive --expected-version required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return deliveryGroupFail(errOut, 2, err.Error())
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return deliveryGroupFail(errOut, 1, err.Error())
	}
	payload := map[string]any{"expected_version": opts.expectedVersion}
	var detail domain.DeliveryUnitDetail
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/acp/v1/delivery-groups/"+opts.groupID+"/units/"+opts.unitID+"/verify", key, deliveryGroupVerifyClientTimeout, payload, &detail)
	if err != nil {
		return deliveryGroupFail(errOut, 1, formatProjectError(err, key, false))
	}
	if detail.Unit.ID != opts.unitID {
		return deliveryGroupFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "delivery-groups", strings.TrimSpace(string(raw)), opts.unitID, key)
}

func runDeliveryGroupDeliver(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl delivery-groups deliver",
		&opts,
		"Owner-only: execute delivery gate for a group or one unit (fails closed in local-only mode without an external target).",
	)
	fs.StringVar(&opts.groupID, "group", "", "delivery group UUID (required)")
	fs.StringVar(&opts.action, "action", "", "delivery action (publish_branch|create_pull_request|merge_target_branch|release)")
	fs.StringVar(&opts.unitID, "unit", "", "optional single unit UUID")
	fs.StringVar(&opts.baseRevision, "base-revision", "", "exact recorded base_revision SHA (required when --unit is set)")
	fs.StringVar(&opts.assembledRev, "assembled-revision", "", "exact recorded assembled_revision SHA (required when --unit is set)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return deliveryGroupFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.groupID) {
		return deliveryGroupFail(errOut, 2, "valid --group UUID required")
	}
	action := domain.DeliveryAction(opts.action)
	if !domain.ValidDeliveryAction(action) {
		return deliveryGroupFail(errOut, 2, "valid --action required (publish_branch|create_pull_request|merge_target_branch|release)")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return deliveryGroupFail(errOut, 2, err.Error())
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return deliveryGroupFail(errOut, 1, err.Error())
	}
	if opts.unitID == "" {
		if opts.baseRevision != "" || opts.assembledRev != "" {
			return deliveryGroupFail(errOut, 2, "--base-revision and --assembled-revision require --unit")
		}
		var report app.DeliverDeliveryGroupReport
		raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/acp/v1/delivery-groups/"+opts.groupID+"/deliveries", key, deliveryGroupClientTimeout, map[string]any{"action": action}, &report)
		if err != nil {
			return deliveryGroupFail(errOut, 1, formatProjectError(err, key, false))
		}
		if report.Group.Group.ID != opts.groupID {
			return deliveryGroupFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
		}
		return printCommittedResult(out, errOut, "delivery-groups", strings.TrimSpace(string(raw)), opts.groupID, key)
	}
	if !validCanonicalID(opts.unitID) {
		return deliveryGroupFail(errOut, 2, "valid --unit UUID required")
	}
	if opts.baseRevision == "" || opts.assembledRev == "" {
		return deliveryGroupFail(errOut, 2, "--base-revision and --assembled-revision are required with --unit")
	}
	payload := map[string]any{
		"action":             action,
		"base_revision":      opts.baseRevision,
		"assembled_revision": opts.assembledRev,
	}
	var delivery domain.DeliveryUnitDelivery
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/acp/v1/delivery-groups/"+opts.groupID+"/units/"+opts.unitID+"/deliveries", key, deliveryGroupClientTimeout, payload, &delivery)
	if err != nil {
		return deliveryGroupFail(errOut, 1, formatProjectError(err, key, false))
	}
	if !validCanonicalID(delivery.ID) {
		return deliveryGroupFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "delivery-groups", strings.TrimSpace(string(raw)), delivery.ID, key)
}

func runDeliveryGroupDeliveryShow(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl delivery-groups delivery",
		&opts,
		"Owner-only: inspect one durable unit delivery record, attempts, and recovery guidance.",
	)
	fs.StringVar(&opts.groupID, "group", "", "delivery group UUID (required)")
	fs.StringVar(&opts.unitID, "unit", "", "delivery unit UUID (required)")
	fs.StringVar(&opts.deliveryID, "delivery", "", "delivery UUID (required)")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return deliveryGroupFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.groupID) || !validCanonicalID(opts.unitID) || !validCanonicalID(opts.deliveryID) {
		return deliveryGroupFail(errOut, 2, "valid --group, --unit, and --delivery UUIDs required")
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return deliveryGroupFail(errOut, 1, err.Error())
	}
	var detail store.DeliveryUnitDeliveryDetail
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/acp/v1/delivery-groups/"+opts.groupID+"/units/"+opts.unitID+"/deliveries/"+opts.deliveryID, "", projectDefaultClientTimeout, nil, &detail)
	if err != nil {
		return deliveryGroupFail(errOut, 1, formatProjectError(err, "", false))
	}
	if detail.Delivery.ID != opts.deliveryID || detail.Attempts == nil {
		return deliveryGroupFail(errOut, 1, "invalid API response")
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func runDeliveryGroupDeliveryResolve(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl delivery-groups resolve",
		&opts,
		"Owner-only: manually reconcile an unknown unit delivery outcome after external verification.",
	)
	fs.StringVar(&opts.groupID, "group", "", "delivery group UUID (required)")
	fs.StringVar(&opts.unitID, "unit", "", "delivery unit UUID (required)")
	fs.StringVar(&opts.deliveryID, "delivery", "", "delivery UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "current delivery version (required)")
	fs.StringVar(&opts.resolution, "resolution", "", "reconciliation outcome (confirm_succeeded|confirm_not_applied)")
	fs.StringVar(&opts.reason, "reason", "", "verification evidence explaining reconciliation (required)")
	fs.StringVar(&opts.externalRef, "external-ref", "", "optional verified external reference (only for confirm_succeeded)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return deliveryGroupFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.groupID) || !validCanonicalID(opts.unitID) || !validCanonicalID(opts.deliveryID) {
		return deliveryGroupFail(errOut, 2, "valid --group, --unit, and --delivery UUIDs required")
	}
	if !opts.hasExpectedVer || opts.expectedVersion < 1 {
		return deliveryGroupFail(errOut, 2, "positive --expected-version required")
	}
	if !domain.ValidRevisionDeliveryResolution(opts.resolution) {
		return deliveryGroupFail(errOut, 2, "invalid --resolution (expected confirm_succeeded or confirm_not_applied)")
	}
	if strings.TrimSpace(opts.reason) == "" {
		return deliveryGroupFail(errOut, 2, "--reason is required")
	}
	if opts.externalRef != "" && opts.resolution != domain.RevisionDeliveryResolveConfirmSucceeded {
		return deliveryGroupFail(errOut, 2, "--external-ref is only allowed for confirm_succeeded")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return deliveryGroupFail(errOut, 2, err.Error())
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return deliveryGroupFail(errOut, 1, err.Error())
	}
	payload := map[string]any{
		"expected_version": opts.expectedVersion,
		"resolution":       opts.resolution,
		"reason":           opts.reason,
	}
	if opts.externalRef != "" {
		payload["external_ref"] = opts.externalRef
	}
	var updated domain.DeliveryUnitDelivery
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/acp/v1/delivery-groups/"+opts.groupID+"/units/"+opts.unitID+"/deliveries/"+opts.deliveryID+"/resolve", key, projectDefaultClientTimeout, payload, &updated)
	if err != nil {
		return deliveryGroupFail(errOut, 1, formatProjectError(err, key, false))
	}
	if updated.ID != opts.deliveryID {
		return deliveryGroupFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "delivery-groups", strings.TrimSpace(string(raw)), updated.ID, key)
}

func runDeliveryGroupReconcile(args []string, out, errOut io.Writer) int {
	var opts deliveryGroupCLIOptions
	fs := newDeliveryGroupFlagSet(
		"artelctl delivery-groups reconcile",
		&opts,
		"Owner-only: inspect and reconcile unknown unit deliveries using a configured read-only inspector.",
	)
	fs.StringVar(&opts.groupID, "group", "", "delivery group UUID (required)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseDeliveryGroupFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return deliveryGroupFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.groupID) {
		return deliveryGroupFail(errOut, 2, "valid --group UUID required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return deliveryGroupFail(errOut, 2, err.Error())
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return deliveryGroupFail(errOut, 1, err.Error())
	}
	var report app.ReconcileDeliveryGroupReport
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/acp/v1/delivery-groups/"+opts.groupID+"/reconcile", key, deliveryGroupClientTimeout, map[string]any{}, &report)
	if err != nil {
		return deliveryGroupFail(errOut, 1, formatProjectError(err, key, false))
	}
	if report.Group.Group.ID != opts.groupID {
		return deliveryGroupFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "delivery-groups", strings.TrimSpace(string(raw)), opts.groupID, key)
}

func formatDeliveryGroupText(detail domain.DeliveryGroupDetail) string {
	var lines []string
	g := detail.Group
	lines = append(lines,
		fmt.Sprintf("Group: %s (v%d)", g.ID, g.Version),
		fmt.Sprintf("Project: %s | Selection: %s | Mode: %s | Status: %s", g.ProjectID, g.SelectionKind, g.RequestedMode, detail.Status),
		fmt.Sprintf("Target branch: %s | Mode allowed now: %t", sanitizeOutcomeInline(g.TargetBranch), detail.ModeAllowedNow),
	)
	if g.GoalID != "" {
		lines = append(lines, "Goal ID: "+sanitizeOutcomeInline(g.GoalID))
	}
	if g.Goal != "" {
		lines = append(lines, "Goal: "+sanitizeOutcomeInline(g.Goal))
	}
	lines = append(lines, formatDecisionLines(g)...)
	lines = append(lines, formatLiveGitLines(detail.Git)...)
	lines = append(lines, fmt.Sprintf("Runtime scope: %s (external_delivery_enabled=%t)", detail.Permissions.RuntimeDeliveryScope, detail.Permissions.RuntimeExternalDeliveryEnabled))
	lines = append(lines, fmt.Sprintf("Effective permissions: publish_branch=%t create_pull_request=%t merge_target_branch=%t release=%t",
		detail.Permissions.Effective.PublishBranch, detail.Permissions.Effective.CreatePullRequest,
		detail.Permissions.Effective.MergeTargetBranch, detail.Permissions.Effective.Release))
	if len(detail.BlockingReasons) > 0 {
		lines = append(lines, "Blocking reasons:")
		for _, reason := range detail.BlockingReasons {
			lines = append(lines, "  - "+sanitizeOutcomeInline(reason))
		}
	}
	lines = append(lines, "Members:")
	for _, m := range detail.Members {
		lines = append(lines, formatMemberLine(m))
	}
	lines = append(lines, "Units:")
	if len(detail.Units) == 0 {
		lines = append(lines, "  (none)")
	} else {
		for _, u := range detail.Units {
			lines = append(lines, formatUnitLines(u)...)
		}
	}
	return strings.Join(lines, "\n")
}

func formatDecisionLines(g domain.DeliveryGroup) []string {
	var lines []string
	line := fmt.Sprintf("Decision: %s", g.DecisionState)
	if g.ResolvedStrategy != "" {
		line += fmt.Sprintf(" | Strategy: %s", g.ResolvedStrategy)
	}
	if g.DecisionSource != "" {
		line += fmt.Sprintf(" | Source: %s", g.DecisionSource)
	}
	if g.DecisionAgentLabel != "" {
		line += fmt.Sprintf(" (%s)", sanitizeOutcomeInline(g.DecisionAgentLabel))
	}
	lines = append(lines, line)
	if g.DecisionExplanation != "" {
		lines = append(lines, "Explanation: "+sanitizeOutcomeInline(g.DecisionExplanation))
	}
	return lines
}

func formatLiveGitLines(git *domain.DeliveryGroupGitStatus) []string {
	if git == nil {
		return nil
	}
	if !git.Healthy {
		return []string{"Live Git: unhealthy (" + sanitizeOutcomeInline(git.Error) + ")"}
	}
	return []string{fmt.Sprintf("Live Git: %s @ %s", sanitizeOutcomeInline(git.TargetBranch), sanitizeOutcomeInline(git.LiveTargetHead))}
}

func formatMemberLine(m domain.DeliveryGroupMemberStatus) string {
	line := fmt.Sprintf("  - %s state=%s readiness=%s", m.RequestID, m.RequestState, m.Readiness)
	if m.VerifiedRevision != "" {
		line += " verified_sha=" + sanitizeOutcomeInline(m.VerifiedRevision)
	}
	if m.BlockedReason != "" {
		line += " blocked=" + sanitizeOutcomeInline(m.BlockedReason)
	}
	if len(m.DependsOn) > 0 {
		line += " depends_on=" + strings.Join(m.DependsOn, ",")
	}
	return line
}

func formatUnitLines(u domain.DeliveryUnitDetail) []string {
	lines := []string{
		fmt.Sprintf("  - #%d %s (%s v%d) readiness=%s assembly=%s verification=%s(satisfied=%t)",
			u.Unit.MergeOrder, sanitizeOutcomeInline(u.Unit.UnitKey), u.Unit.ID, u.Unit.Version,
			u.ReadinessState, u.Unit.AssemblyState, u.Verification.State, u.Verification.Satisfied),
	}
	if u.Unit.DeliveryBranch != "" {
		lines = append(lines, fmt.Sprintf("    branch=%s base=%s head=%s",
			sanitizeOutcomeInline(u.Unit.DeliveryBranch), sanitizeOutcomeInline(u.Unit.BaseRevision), sanitizeOutcomeInline(u.Unit.AssembledRevision)))
	}
	if len(u.Unit.DependsOnUnits) > 0 {
		lines = append(lines, "    depends_on_units="+strings.Join(u.Unit.DependsOnUnits, ","))
	}
	if u.Git != nil {
		lines = append(lines, fmt.Sprintf("    live_git: target=%s branch_exists=%t branch_matches=%t base_drifted=%t needs_reassembly=%t",
			sanitizeOutcomeInline(u.Git.LiveTargetHead), u.Git.DeliveryBranchExists, u.Git.DeliveryBranchMatches, u.Git.BaseDrifted, u.Git.NeedsReassembly))
	}
	if len(u.Links) == 0 {
		lines = append(lines, "    links: (none)")
	} else {
		for _, link := range u.Links {
			lines = append(lines, fmt.Sprintf("    link: %s -> %s (base=%s head=%s)",
				link.Action, sanitizeOutcomeInline(link.ExternalRef), sanitizeOutcomeInline(link.BaseRevision), sanitizeOutcomeInline(link.AssembledRevision)))
		}
	}
	return lines
}
