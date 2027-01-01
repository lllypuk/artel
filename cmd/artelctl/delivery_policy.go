package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const projectDeliveryPolicyUsage = `Usage: artelctl projects delivery-policy <show|set> [flags]

Commands:
  show  Inspect owner-configured project delivery permissions via GET /v1/projects/{id}/delivery-policy (--project UUID)
  set   Configure explicit independent project delivery permissions via PUT /v1/projects/{id}/delivery-policy (--project UUID, --expected-version N, at least one of --publish-branch|--create-pull-request|--merge-target-branch|--release=true|false)

Notes:
  - Owner-only: requires --token-file; agent credentials are rejected.
  - All four permissions default to false (local-only).
  - Separate from card stages and local Git verification.`

const requestDeliveryPolicyUsage = `Usage: artelctl requests delivery-policy <show|set> [flags]

Commands:
  show  Inspect effective request delivery permissions, narrowing bounds, and clamped stale permissions via GET /acp/v1/requests/{request}/delivery-policy (--request UUID)
  set   Narrow per-request delivery bounds via PUT /acp/v1/requests/{request}/delivery-policy (--request UUID, --expected-version N, at least one of --publish-branch|--create-pull-request|--merge-target-branch|--release=true|false)

Notes:
  - Owner-only: requires --token-file; agent credentials are rejected.
  - A request may only narrow current project permissions and can never expand them.`

type optionalBoolFlag struct {
	set   bool
	value bool
}

func (f *optionalBoolFlag) String() string {
	if !f.set {
		return ""
	}
	return strconv.FormatBool(f.value)
}

func (f *optionalBoolFlag) Set(raw string) error {
	switch raw {
	case "true":
		f.value = true
		f.set = true
		return nil
	case "false":
		f.value = false
		f.set = true
		return nil
	default:
		return errors.New("expected true or false")
	}
}

func (f *optionalBoolFlag) ptr() *bool {
	if !f.set {
		return nil
	}
	v := f.value
	return &v
}

type deliveryPolicyCLIOptions struct {
	endpoint        string
	tokenPath       string
	projectID       string
	requestID       string
	cardID          string
	deliveryID      string
	requestKey      string
	expectedVersion int64
	hasExpectedVer  bool
	publishBranch   optionalBoolFlag
	createPR        optionalBoolFlag
	mergeTarget     optionalBoolFlag
	release         optionalBoolFlag
	resolution      string
	reason          string
	externalRef     string
	after           int64
	limit           int
}

func runProjectsDeliveryPolicy(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return projectsFail(errOut, 2, projectDeliveryPolicyUsage)
	}
	switch args[0] {
	case "--help", "-h":
		return printOutput(out, projectDeliveryPolicyUsage)
	case "show":
		return runProjectDeliveryPolicyShow(args[1:], out, errOut)
	case "set":
		return runProjectDeliveryPolicySet(args[1:], out, errOut)
	default:
		return projectsFail(errOut, 2, projectDeliveryPolicyUsage)
	}
}

func runRequestsDeliveryPolicy(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return resultFail(errOut, "requests", 2, requestDeliveryPolicyUsage)
	}
	switch args[0] {
	case "--help", "-h":
		return printOutput(out, requestDeliveryPolicyUsage)
	case "show":
		return runRequestDeliveryPolicyShow(args[1:], out, errOut)
	case "set":
		return runRequestDeliveryPolicySet(args[1:], out, errOut)
	default:
		return resultFail(errOut, "requests", 2, requestDeliveryPolicyUsage)
	}
}

func newDeliveryPolicyFlagSet(prefix string, opts *deliveryPolicyCLIOptions, usageDesc string) *flag.FlagSet {
	fs := flag.NewFlagSet(prefix, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.endpoint, "endpoint", "", "local daemon URL")
	fs.StringVar(&opts.tokenPath, "token-file", "", "private owner credential")
	_ = fs.Bool("json", false, "JSON output (always enabled)")
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintf(w, "Usage: %s [flags]\n", prefix)
		_, _ = fmt.Fprintln(w, usageDesc)
		fs.PrintDefaults()
	}
	return fs
}

func parseDeliveryPolicyFlags(fs *flag.FlagSet, args []string, opts *deliveryPolicyCLIOptions, out io.Writer) (helpShown bool, errMsg string) {
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(out)
		fs.Usage()
		return true, ""
	} else if err != nil || fs.NArg() != 0 {
		return false, "invalid options"
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "expected-version" {
			opts.hasExpectedVer = true
		}
	})
	if hasEmptyEndpointFlag(fs) || local.Endpoint(opts.endpoint) != nil {
		return false, "invalid loopback endpoint"
	}
	return false, ""
}

func addDeliveryPermissionFlags(fs *flag.FlagSet, opts *deliveryPolicyCLIOptions) {
	fs.Int64Var(&opts.expectedVersion, "expected-version", -1, "current policy version for optimistic concurrency (0 when unset)")
	fs.Var(&opts.publishBranch, "publish-branch", "explicit permission to publish working branch (true|false)")
	fs.Var(&opts.createPR, "create-pull-request", "explicit permission to create PR/MR (true|false)")
	fs.Var(&opts.mergeTarget, "merge-target-branch", "explicit permission to merge into target branch (true|false)")
	fs.Var(&opts.release, "release", "explicit permission to create a release (true|false)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
}

func runProjectDeliveryPolicyShow(args []string, out, errOut io.Writer) int {
	var opts deliveryPolicyCLIOptions
	fs := newDeliveryPolicyFlagSet(
		"artelctl projects delivery-policy show",
		&opts,
		"Owner-only: inspect declared project delivery boundary permissions (local-only by default).",
	)
	fs.StringVar(&opts.projectID, "project", "", "project UUID (required)")
	if help, msg := parseDeliveryPolicyFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return projectsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.projectID) {
		return projectsFail(errOut, 2, "valid --project UUID required")
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return projectsFail(errOut, 1, err.Error())
	}
	var policy domain.ProjectDeliveryPolicy
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/v1/projects/"+opts.projectID+"/delivery-policy", "", projectDefaultClientTimeout, nil, &policy)
	if err != nil {
		return projectsFail(errOut, 1, formatProjectError(err, "", false))
	}
	if policy.ProjectID != opts.projectID || policy.RuntimeDeliveryScope != domain.RuntimeDeliveryScopeLocal {
		return projectsFail(errOut, 1, "invalid API response")
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func runProjectDeliveryPolicySet(args []string, out, errOut io.Writer) int {
	var opts deliveryPolicyCLIOptions
	fs := newDeliveryPolicyFlagSet(
		"artelctl projects delivery-policy set",
		&opts,
		"Owner-only: update explicit independent delivery boundary permissions for a project.",
	)
	fs.StringVar(&opts.projectID, "project", "", "project UUID (required)")
	addDeliveryPermissionFlags(fs, &opts)
	if help, msg := parseDeliveryPolicyFlags(fs, args, &opts, out); help {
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
	payload := store.SetProjectDeliveryPolicyInput{
		ExpectedVersion:   opts.expectedVersion,
		PublishBranch:     opts.publishBranch.ptr(),
		CreatePullRequest: opts.createPR.ptr(),
		MergeTargetBranch: opts.mergeTarget.ptr(),
		Release:           opts.release.ptr(),
	}
	if payload.Patch().IsEmpty() {
		return projectsFail(errOut, 2, "at least one delivery permission flag is required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return projectsFail(errOut, 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return projectsFail(errOut, 1, err.Error())
	}
	var policy domain.ProjectDeliveryPolicy
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPut, "/v1/projects/"+opts.projectID+"/delivery-policy", key, projectDefaultClientTimeout, payload, &policy)
	if err != nil {
		return projectsFail(errOut, 1, formatProjectError(err, key, false))
	}
	if policy.ProjectID != opts.projectID || policy.Version < 1 {
		return projectsFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "projects", strings.TrimSpace(string(raw)), policy.ProjectID, key)
}

func runRequestDeliveryPolicyShow(args []string, out, errOut io.Writer) int {
	var opts deliveryPolicyCLIOptions
	fs := newDeliveryPolicyFlagSet(
		"artelctl requests delivery-policy show",
		&opts,
		"Owner-only: inspect effective request delivery permissions, narrowing bounds, and clamped stale permissions.",
	)
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	if help, msg := parseDeliveryPolicyFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return resultFail(errOut, "requests", 2, msg)
	}
	if !validCanonicalID(opts.requestID) {
		return resultFail(errOut, "requests", 2, "valid --request UUID required")
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	var policy domain.RequestDeliveryPolicy
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/acp/v1/requests/"+opts.requestID+"/delivery-policy", "", projectDefaultClientTimeout, nil, &policy)
	if err != nil {
		return resultFail(errOut, "requests", 1, formatProjectError(err, "", false))
	}
	if policy.RequestID != opts.requestID || policy.ClampedByProject == nil {
		return resultFail(errOut, "requests", 1, "invalid API response")
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func runRequestDeliveryPolicySet(args []string, out, errOut io.Writer) int {
	var opts deliveryPolicyCLIOptions
	fs := newDeliveryPolicyFlagSet(
		"artelctl requests delivery-policy set",
		&opts,
		"Owner-only: narrow per-request delivery permissions within the current project policy.",
	)
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	addDeliveryPermissionFlags(fs, &opts)
	if help, msg := parseDeliveryPolicyFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return resultFail(errOut, "requests", 2, msg)
	}
	if !validCanonicalID(opts.requestID) {
		return resultFail(errOut, "requests", 2, "valid --request UUID required")
	}
	if !opts.hasExpectedVer || opts.expectedVersion < 0 {
		return resultFail(errOut, "requests", 2, "non-negative --expected-version required")
	}
	payload := store.SetRequestDeliveryPolicyInput{
		ExpectedVersion:   opts.expectedVersion,
		PublishBranch:     opts.publishBranch.ptr(),
		CreatePullRequest: opts.createPR.ptr(),
		MergeTargetBranch: opts.mergeTarget.ptr(),
		Release:           opts.release.ptr(),
	}
	if payload.Patch().IsEmpty() {
		return resultFail(errOut, "requests", 2, "at least one delivery permission flag is required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	var policy domain.RequestDeliveryPolicy
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPut, "/acp/v1/requests/"+opts.requestID+"/delivery-policy", key, projectDefaultClientTimeout, payload, &policy)
	if err != nil {
		return resultFail(errOut, "requests", 1, formatProjectError(err, key, false))
	}
	if policy.RequestID != opts.requestID || policy.RequestLimitVersion < 1 {
		return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "requests", strings.TrimSpace(string(raw)), policy.RequestID, key)
}

func runRequestsDeliveries(args []string, out, errOut io.Writer) int {
	var opts deliveryPolicyCLIOptions
	fs := newDeliveryPolicyFlagSet(
		"artelctl requests deliveries",
		&opts,
		"Owner-only: list durable revision delivery outcomes for a request.",
	)
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	fs.StringVar(&opts.cardID, "card", "", "optional task card UUID for task_result_v1 per-card deliveries")
	fs.Int64Var(&opts.after, "after", 0, "pagination sequence cursor")
	fs.IntVar(&opts.limit, "limit", 20, "maximum items per page (1..100)")
	if help, msg := parseDeliveryPolicyFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return resultFail(errOut, "requests", 2, msg)
	}
	if !validCanonicalID(opts.requestID) || (opts.cardID != "" && !validCanonicalID(opts.cardID)) {
		return resultFail(errOut, "requests", 2, "valid --request (and optional --card) UUID required")
	}
	if opts.after < 0 || opts.limit < 1 || opts.limit > 100 {
		return resultFail(errOut, "requests", 2, "invalid --after or --limit")
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	q := url.Values{}
	if opts.after > 0 {
		q.Set("after", strconv.FormatInt(opts.after, 10))
	}
	if opts.limit != 20 {
		q.Set("limit", strconv.Itoa(opts.limit))
	}
	path := "/acp/v1/requests/" + opts.requestID + "/deliveries"
	if opts.cardID != "" {
		path = "/acp/v1/requests/" + opts.requestID + "/cards/" + opts.cardID + "/deliveries"
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	if opts.cardID != "" {
		var page store.CardDeliveryPage
		raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, path, "", projectDefaultClientTimeout, nil, &page)
		if err != nil {
			return resultFail(errOut, "requests", 1, formatProjectError(err, "", false))
		}
		if page.Items == nil {
			return resultFail(errOut, "requests", 1, "invalid API response")
		}
		return printOutput(out, strings.TrimSpace(string(raw)))
	}
	var page store.RevisionDeliveryPage
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, path, "", projectDefaultClientTimeout, nil, &page)
	if err != nil {
		return resultFail(errOut, "requests", 1, formatProjectError(err, "", false))
	}
	if !validCanonicalID(page.InstanceID) || page.Deliveries == nil {
		return resultFail(errOut, "requests", 1, "invalid API response")
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func runRequestsDeliveryShow(args []string, out, errOut io.Writer) int {
	var opts deliveryPolicyCLIOptions
	fs := newDeliveryPolicyFlagSet(
		"artelctl requests delivery",
		&opts,
		"Owner-only: inspect one durable revision or per-card delivery record, its attempts, and recovery guidance (wait for in_progress; reconcile only unknown via delivery-resolve).",
	)
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	fs.StringVar(&opts.cardID, "card", "", "optional task card UUID for task_result_v1 per-card delivery")
	fs.StringVar(&opts.deliveryID, "delivery", "", "delivery UUID (required)")
	if help, msg := parseDeliveryPolicyFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return resultFail(errOut, "requests", 2, msg)
	}
	if !validCanonicalID(opts.requestID) || !validCanonicalID(opts.deliveryID) || (opts.cardID != "" && !validCanonicalID(opts.cardID)) {
		return resultFail(errOut, "requests", 2, "valid --request, --delivery (and optional --card) UUIDs required")
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	path := "/acp/v1/requests/" + opts.requestID + "/deliveries/" + opts.deliveryID
	if opts.cardID != "" {
		path = "/acp/v1/requests/" + opts.requestID + "/cards/" + opts.cardID + "/deliveries/" + opts.deliveryID
		var detail domain.CardDeliveryDetail
		raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, path, "", projectDefaultClientTimeout, nil, &detail)
		if err != nil {
			return resultFail(errOut, "requests", 1, formatProjectError(err, "", false))
		}
		if detail.Delivery.ID != opts.deliveryID || detail.Attempts == nil {
			return resultFail(errOut, "requests", 1, "invalid API response")
		}
		return printOutput(out, strings.TrimSpace(string(raw)))
	}
	var detail domain.RevisionDeliveryDetail
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, path, "", projectDefaultClientTimeout, nil, &detail)
	if err != nil {
		return resultFail(errOut, "requests", 1, formatProjectError(err, "", false))
	}
	if detail.Delivery.ID != opts.deliveryID || detail.Attempts == nil {
		return resultFail(errOut, "requests", 1, "invalid API response")
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func runRequestsDeliveryResolve(args []string, out, errOut io.Writer) int {
	var opts deliveryPolicyCLIOptions
	fs := newDeliveryPolicyFlagSet(
		"artelctl requests delivery-resolve",
		&opts,
		"Owner-only: reconcile an unknown revision or per-card delivery outcome after external verification (only state=unknown is reconcilable; wait for in_progress attempts or daemon restart recovery first).",
	)
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	fs.StringVar(&opts.cardID, "card", "", "optional task card UUID for task_result_v1 per-card delivery")
	fs.StringVar(&opts.deliveryID, "delivery", "", "delivery UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "current delivery version (required)")
	fs.StringVar(&opts.resolution, "resolution", "", "reconciliation outcome (confirm_succeeded|confirm_not_applied)")
	fs.StringVar(&opts.reason, "reason", "", "verification evidence explaining reconciliation (required)")
	fs.StringVar(&opts.externalRef, "external-ref", "", "optional verified external reference (only for confirm_succeeded)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseDeliveryPolicyFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return resultFail(errOut, "requests", 2, msg)
	}
	if !validCanonicalID(opts.requestID) || !validCanonicalID(opts.deliveryID) || (opts.cardID != "" && !validCanonicalID(opts.cardID)) {
		return resultFail(errOut, "requests", 2, "valid --request, --delivery (and optional --card) UUIDs required")
	}
	if !opts.hasExpectedVer || opts.expectedVersion < 1 {
		return resultFail(errOut, "requests", 2, "positive --expected-version required")
	}
	if !domain.ValidRevisionDeliveryResolution(opts.resolution) {
		return resultFail(errOut, "requests", 2, "invalid --resolution (expected confirm_succeeded or confirm_not_applied)")
	}
	if strings.TrimSpace(opts.reason) == "" {
		return resultFail(errOut, "requests", 2, "--reason is required")
	}
	if opts.externalRef != "" && opts.resolution != domain.RevisionDeliveryResolveConfirmSucceeded {
		return resultFail(errOut, "requests", 2, "--external-ref is only allowed for confirm_succeeded")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	payload := store.ResolveRevisionDeliveryInput{
		ExpectedVersion: opts.expectedVersion,
		Resolution:      opts.resolution,
		Reason:          opts.reason,
		ExternalRef:     opts.externalRef,
	}
	if opts.cardID != "" {
		path := "/acp/v1/requests/" + opts.requestID + "/cards/" + opts.cardID + "/deliveries/" + opts.deliveryID + "/resolve"
		var updated domain.CardDelivery
		raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, path, key, projectDefaultClientTimeout, payload, &updated)
		if err != nil {
			return resultFail(errOut, "requests", 1, formatProjectError(err, key, false))
		}
		if updated.ID != opts.deliveryID {
			return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
		}
		return printCommittedResult(out, errOut, "requests", strings.TrimSpace(string(raw)), updated.ID, key)
	}
	path := "/acp/v1/requests/" + opts.requestID + "/deliveries/" + opts.deliveryID + "/resolve"
	var updated domain.RevisionDelivery
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, path, key, projectDefaultClientTimeout, payload, &updated)
	if err != nil {
		return resultFail(errOut, "requests", 1, formatProjectError(err, key, false))
	}
	if updated.ID != opts.deliveryID {
		return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "requests", strings.TrimSpace(string(raw)), updated.ID, key)
}
