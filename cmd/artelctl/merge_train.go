package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

const mergeTrainUsage = `Usage: artelctl merge-train <list|enqueue|show|attach-fix|decide|approval|reconcile|resolve|cancel> [flags]

Commands:
  list        Inspect sequential task MR merge train queues via GET /v1/merge-train or /acp/v1/projects/{project}/merge-train (--format json|text)
  enqueue     Enqueue one Request or one separate_prs DeliveryGroup onto the merge train (--project UUID, --request UUID | --group UUID)
  show        Inspect full merge train item detail, attempts, intents, timings, and recovery guide (--item UUID, --format json|text)
  attach-fix  Attach a closed replacement Request to the same merge train item and MR (--item UUID, --request UUID, --expected-version N)
  decide      Record an explicit owner decision on needs_decision items (--item UUID, --expected-version N, --action reopen_mr|cancel, --reason TEXT)
  approval    Bump approval_version on an item and invalidate prior verdicts (--item UUID, --expected-version N, --approval-version N)
  reconcile   Run read-only recipient reconciliation for an unknown intent (--item UUID)
  resolve     Manually resolve an unknown external intent (--item UUID, --intent UUID, --expected-version N, --resolution confirm_succeeded|confirm_not_applied, --reason TEXT)
  cancel      Cancel a non-terminal merge train item (--item UUID, --expected-version N, --reason TEXT)

Notes:
  - Owner-only: requires owner credential (--token-file / ARTEL_TOKEN_FILE); agent grants (--agent-file or ARTEL_REQUEST_CREDENTIAL_FILE) are rejected.
  - Output is machine-readable JSON on stdout by default (list and show also support --format text).`

type mergeTrainCLIOptions struct {
	endpoint        string
	tokenPath       string
	projectID       string
	requestID       string
	groupID         string
	itemID          string
	intentID        string
	requestKey      string
	targetBranch    string
	dependsOn       stringSliceFlag
	finalCheckProf  string
	approvalVersion int64
	expectedVersion int64
	action          string
	resolution      string
	reason          string
	mrID            string
	mrIID           string
	mrURL           string
	externalRef     string
	mergedRevision  string
	format          string
	visited         map[string]bool
}

func (o mergeTrainCLIOptions) hasFlag(name string) bool {
	return o.visited[name]
}

func mergeTrainCmd(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return mergeTrainFail(errOut, 2, mergeTrainUsage)
	}
	switch args[0] {
	case "--help", "-h":
		return printOutput(out, mergeTrainUsage)
	case "list":
		return runMergeTrainList(args[1:], out, errOut)
	case "enqueue":
		return runMergeTrainEnqueue(args[1:], out, errOut)
	case "show":
		return runMergeTrainShow(args[1:], out, errOut)
	case "attach-fix":
		return runMergeTrainAttachFix(args[1:], out, errOut)
	case "decide":
		return runMergeTrainDecide(args[1:], out, errOut)
	case "approval":
		return runMergeTrainApproval(args[1:], out, errOut)
	case "reconcile":
		return runMergeTrainReconcile(args[1:], out, errOut)
	case "resolve":
		return runMergeTrainResolve(args[1:], out, errOut)
	case "cancel":
		return runMergeTrainCancel(args[1:], out, errOut)
	default:
		return mergeTrainFail(errOut, 2, mergeTrainUsage)
	}
}

func mergeTrainFail(errOut io.Writer, code int, msg string) int {
	_, _ = fmt.Fprintln(errOut, "artelctl merge-train:", msg)
	return code
}

func newMergeTrainFlagSet(name string, opts *mergeTrainCLIOptions, summary string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(fs.Output(), "Usage: %s [flags]\n\n%s\n\nFlags:\n", name, summary)
		fs.PrintDefaults()
	}
	fs.StringVar(&opts.endpoint, "endpoint", strings.TrimSpace(os.Getenv("ARTEL_ENDPOINT")), "local arteld loopback endpoint")
	fs.StringVar(&opts.tokenPath, "token-file", "", "private owner token file (owner-only)")
	return fs
}

func parseMergeTrainFlags(fs *flag.FlagSet, args []string, opts *mergeTrainCLIOptions, out io.Writer) (bool, string) {
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			fs.SetOutput(out)
			fs.Usage()
			return true, ""
		}
		return false, "invalid arguments"
	}
	if fs.NArg() != 0 {
		return false, "unexpected positional arguments"
	}
	if hasEmptyEndpointFlag(fs) {
		return false, "invalid local endpoint"
	}
	opts.visited = map[string]bool{}
	fs.Visit(func(f *flag.Flag) {
		opts.visited[f.Name] = true
	})
	if opts.hasFlag("token-file") && strings.TrimSpace(opts.tokenPath) == "" {
		return false, "invalid --token-file"
	}
	if opts.hasFlag("request-id") && !validCanonicalID(opts.requestKey) {
		return false, "invalid --request-id"
	}
	return false, ""
}

func runMergeTrainList(args []string, out, errOut io.Writer) int {
	var opts mergeTrainCLIOptions
	fs := newMergeTrainFlagSet("artelctl merge-train list", &opts, "Owner-only: inspect task MR merge train queues.")
	fs.StringVar(&opts.projectID, "project", "", "optional project UUID filter")
	fs.StringVar(&opts.targetBranch, "target-branch", "", "optional target branch filter")
	fs.StringVar(&opts.format, "format", "json", "output format: json or text")
	if help, msg := parseMergeTrainFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return mergeTrainFail(errOut, 2, msg)
	}
	if opts.format != "json" && opts.format != "text" {
		return mergeTrainFail(errOut, 2, "invalid --format (expected json or text)")
	}
	if opts.hasFlag("project") && !validCanonicalID(opts.projectID) {
		return mergeTrainFail(errOut, 2, "valid --project UUID required")
	}
	if opts.hasFlag("target-branch") && !domain.ValidDeliveryBranchName(opts.targetBranch) {
		return mergeTrainFail(errOut, 2, "invalid --target-branch")
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return mergeTrainFail(errOut, 1, err.Error())
	}
	path := "/v1/merge-train"
	params := url.Values{}
	if opts.projectID != "" {
		path = "/acp/v1/projects/" + opts.projectID + "/merge-train"
	}
	if opts.targetBranch != "" {
		params.Set("target_branch", opts.targetBranch)
	}
	if encoded := params.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var view domain.MergeTrainQueueView
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, path, "", projectDefaultClientTimeout, nil, &view)
	if err != nil {
		return mergeTrainFail(errOut, 1, formatProjectError(err, "", false))
	}
	if opts.format == "text" {
		return printOutput(out, formatMergeTrainQueueText(view))
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func runMergeTrainEnqueue(args []string, out, errOut io.Writer) int {
	var opts mergeTrainCLIOptions
	fs := newMergeTrainFlagSet("artelctl merge-train enqueue", &opts, "Owner-only: enqueue one Request or separate_prs DeliveryGroup onto the merge train.")
	fs.StringVar(&opts.projectID, "project", "", "project UUID (required)")
	fs.StringVar(&opts.requestID, "request", "", "request UUID (mutually exclusive with --group)")
	fs.StringVar(&opts.groupID, "group", "", "separate_prs delivery group UUID (mutually exclusive with --request)")
	fs.StringVar(&opts.targetBranch, "target-branch", "", "target branch (default main; only with --request)")
	fs.Var(&opts.dependsOn, "depends-on", "predecessor merge train item UUID (repeatable; only with --request)")
	fs.StringVar(&opts.finalCheckProf, "final-check-profile", "", "optional trusted delivery_checks profile for final plan check")
	fs.Int64Var(&opts.approvalVersion, "approval-version", 0, "optional approval version (>= 1)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseMergeTrainFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return mergeTrainFail(errOut, 2, msg)
	}
	payload, msg := buildMergeTrainEnqueuePayload(opts)
	if msg != "" {
		return mergeTrainFail(errOut, 2, msg)
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return mergeTrainFail(errOut, 2, err.Error())
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return mergeTrainFail(errOut, 1, err.Error())
	}
	var resp map[string]any
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/acp/v1/projects/"+opts.projectID+"/merge-train/items", key, deliveryGroupClientTimeout, payload, &resp)
	if err != nil {
		return mergeTrainFail(errOut, 1, formatProjectError(err, key, false))
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func buildMergeTrainEnqueuePayload(opts mergeTrainCLIOptions) (map[string]any, string) {
	if !validCanonicalID(opts.projectID) {
		return nil, "valid --project UUID required"
	}
	if opts.hasFlag("request") == opts.hasFlag("group") {
		return nil, "specify exactly one of --request or --group"
	}
	payload := map[string]any{}
	if opts.hasFlag("group") {
		if !validCanonicalID(opts.groupID) {
			return nil, "valid --group UUID required"
		}
		if opts.hasFlag("target-branch") || opts.hasFlag("depends-on") {
			return nil, "--target-branch and --depends-on cannot be used with --group"
		}
		payload["delivery_group_id"] = opts.groupID
	} else {
		if !validCanonicalID(opts.requestID) {
			return nil, "valid --request UUID required"
		}
		payload["request_id"] = opts.requestID
		if opts.hasFlag("target-branch") {
			if !domain.ValidDeliveryBranchName(opts.targetBranch) {
				return nil, "invalid --target-branch"
			}
			payload["target_branch"] = opts.targetBranch
		}
		if opts.hasFlag("depends-on") {
			for _, d := range opts.dependsOn {
				if !validCanonicalID(d) {
					return nil, "valid --depends-on item UUID required"
				}
			}
			payload["depends_on"] = []string(opts.dependsOn)
		}
	}
	if opts.hasFlag("final-check-profile") {
		if strings.TrimSpace(opts.finalCheckProf) == "" {
			return nil, "invalid --final-check-profile"
		}
		payload["plan_final_check_profile"] = opts.finalCheckProf
	}
	if opts.hasFlag("approval-version") {
		if opts.approvalVersion < 1 {
			return nil, "--approval-version must be >= 1"
		}
		payload["approval_version"] = opts.approvalVersion
	}
	return payload, ""
}

func runMergeTrainShow(args []string, out, errOut io.Writer) int {
	var opts mergeTrainCLIOptions
	fs := newMergeTrainFlagSet("artelctl merge-train show", &opts, "Owner-only: inspect one merge train item.")
	fs.StringVar(&opts.itemID, "item", "", "merge train item UUID (required)")
	fs.StringVar(&opts.format, "format", "json", "output format: json or text")
	if help, msg := parseMergeTrainFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return mergeTrainFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.itemID) {
		return mergeTrainFail(errOut, 2, "valid --item UUID required")
	}
	if opts.format != "json" && opts.format != "text" {
		return mergeTrainFail(errOut, 2, "invalid --format (expected json or text)")
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return mergeTrainFail(errOut, 1, err.Error())
	}
	var detail domain.MergeTrainItemDetail
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/acp/v1/merge-train/items/"+opts.itemID, "", projectDefaultClientTimeout, nil, &detail)
	if err != nil {
		return mergeTrainFail(errOut, 1, formatProjectError(err, "", false))
	}
	if opts.format == "text" {
		return printOutput(out, formatMergeTrainItemDetailText(detail))
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func runMergeTrainAttachFix(args []string, out, errOut io.Writer) int {
	var opts mergeTrainCLIOptions
	fs := newMergeTrainFlagSet("artelctl merge-train attach-fix", &opts, "Owner-only: attach a closed fix Request to an existing merge train item.")
	fs.StringVar(&opts.itemID, "item", "", "merge train item UUID (required)")
	fs.StringVar(&opts.requestID, "request", "", "closed replacement request UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "expected item version (required)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseMergeTrainFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return mergeTrainFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.itemID) || !validCanonicalID(opts.requestID) || !opts.hasFlag("expected-version") || opts.expectedVersion < 1 {
		return mergeTrainFail(errOut, 2, "valid --item, --request UUIDs and positive --expected-version required")
	}
	return runMergeTrainItemPost(opts, "/acp/v1/merge-train/items/"+opts.itemID+"/attach-fix", map[string]any{
		"expected_version": opts.expectedVersion,
		"request_id":       opts.requestID,
	}, out, errOut)
}

func runMergeTrainDecide(args []string, out, errOut io.Writer) int {
	var opts mergeTrainCLIOptions
	fs := newMergeTrainFlagSet("artelctl merge-train decide", &opts, "Owner-only: record an explicit decision for a merge train item.")
	fs.StringVar(&opts.itemID, "item", "", "merge train item UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "expected item version (required)")
	fs.StringVar(&opts.action, "action", "", "decision action: reopen_mr or cancel (required)")
	fs.StringVar(&opts.reason, "reason", "", "decision reason (required)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseMergeTrainFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return mergeTrainFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.itemID) || !opts.hasFlag("expected-version") || opts.expectedVersion < 1 || !domain.ValidMergeTrainDecisionAction(domain.MergeTrainDecisionAction(opts.action)) || strings.TrimSpace(opts.reason) == "" {
		return mergeTrainFail(errOut, 2, "valid --item, --expected-version, --action (reopen_mr|cancel), and --reason required")
	}
	return runMergeTrainItemPost(opts, "/acp/v1/merge-train/items/"+opts.itemID+"/decide", map[string]any{
		"expected_version": opts.expectedVersion,
		"action":           opts.action,
		"reason":           opts.reason,
	}, out, errOut)
}

func runMergeTrainApproval(args []string, out, errOut io.Writer) int {
	var opts mergeTrainCLIOptions
	fs := newMergeTrainFlagSet("artelctl merge-train approval", &opts, "Owner-only: bump approval_version on an item and invalidate prior verdicts.")
	fs.StringVar(&opts.itemID, "item", "", "merge train item UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "expected item version (required)")
	fs.Int64Var(&opts.approvalVersion, "approval-version", 0, "new approval version (required)")
	fs.StringVar(&opts.reason, "reason", "", "optional reason")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseMergeTrainFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return mergeTrainFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.itemID) || !opts.hasFlag("expected-version") || opts.expectedVersion < 1 || !opts.hasFlag("approval-version") || opts.approvalVersion < 1 {
		return mergeTrainFail(errOut, 2, "valid --item, positive --expected-version, and positive --approval-version required")
	}
	payload := map[string]any{
		"expected_version": opts.expectedVersion,
		"approval_version": opts.approvalVersion,
	}
	if opts.hasFlag("reason") {
		if strings.TrimSpace(opts.reason) == "" {
			return mergeTrainFail(errOut, 2, "invalid --reason")
		}
		payload["reason"] = opts.reason
	}
	return runMergeTrainItemPost(opts, "/acp/v1/merge-train/items/"+opts.itemID+"/approval", payload, out, errOut)
}

func runMergeTrainReconcile(args []string, out, errOut io.Writer) int {
	var opts mergeTrainCLIOptions
	fs := newMergeTrainFlagSet("artelctl merge-train reconcile", &opts, "Owner-only: inspect recipient read-only to reconcile an unknown intent.")
	fs.StringVar(&opts.itemID, "item", "", "merge train item UUID (required)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseMergeTrainFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return mergeTrainFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.itemID) {
		return mergeTrainFail(errOut, 2, "valid --item UUID required")
	}
	return runMergeTrainItemPost(opts, "/acp/v1/merge-train/items/"+opts.itemID+"/reconcile", map[string]any{}, out, errOut)
}

func runMergeTrainResolve(args []string, out, errOut io.Writer) int {
	var opts mergeTrainCLIOptions
	fs := newMergeTrainFlagSet("artelctl merge-train resolve", &opts, "Owner-only: manually resolve an unknown external intent.")
	fs.StringVar(&opts.itemID, "item", "", "merge train item UUID (required)")
	fs.StringVar(&opts.intentID, "intent", "", "unknown intent UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "expected intent version (required)")
	fs.StringVar(&opts.resolution, "resolution", "", "confirm_succeeded or confirm_not_applied (required)")
	fs.StringVar(&opts.reason, "reason", "", "reconciliation reason (required)")
	fs.StringVar(&opts.mrID, "mr-id", "", "confirmed MR ID")
	fs.StringVar(&opts.mrIID, "mr-iid", "", "confirmed MR IID (e.g. !42)")
	fs.StringVar(&opts.mrURL, "mr-url", "", "confirmed MR URL")
	fs.StringVar(&opts.externalRef, "external-ref", "", "confirmed external ref")
	fs.StringVar(&opts.mergedRevision, "merged-revision", "", "confirmed merged commit SHA on target branch")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseMergeTrainFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return mergeTrainFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.itemID) || !validCanonicalID(opts.intentID) || !opts.hasFlag("expected-version") || opts.expectedVersion < 1 || !domain.ValidRevisionDeliveryResolution(opts.resolution) || strings.TrimSpace(opts.reason) == "" {
		return mergeTrainFail(errOut, 2, "valid --item, --intent, --expected-version, --resolution, and --reason required")
	}
	payload := map[string]any{
		"expected_version": opts.expectedVersion,
		"resolution":       opts.resolution,
		"reason":           opts.reason,
	}
	for _, opt := range []struct {
		flagName string
		jsonKey  string
		val      string
	}{
		{"mr-id", "mr_id", opts.mrID},
		{"mr-iid", "mr_iid", opts.mrIID},
		{"mr-url", "mr_url", opts.mrURL},
		{"external-ref", "external_ref", opts.externalRef},
		{"merged-revision", "merged_revision", opts.mergedRevision},
	} {
		if opts.hasFlag(opt.flagName) {
			if strings.TrimSpace(opt.val) == "" {
				return mergeTrainFail(errOut, 2, "invalid --"+opt.flagName)
			}
			payload[opt.jsonKey] = opt.val
		}
	}
	return runMergeTrainItemPost(opts, "/acp/v1/merge-train/items/"+opts.itemID+"/intents/"+opts.intentID+"/resolve", payload, out, errOut)
}

func runMergeTrainCancel(args []string, out, errOut io.Writer) int {
	var opts mergeTrainCLIOptions
	fs := newMergeTrainFlagSet("artelctl merge-train cancel", &opts, "Owner-only: cancel a non-terminal merge train item.")
	fs.StringVar(&opts.itemID, "item", "", "merge train item UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "expected item version (required)")
	fs.StringVar(&opts.reason, "reason", "", "cancellation reason (required)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseMergeTrainFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return mergeTrainFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.itemID) || !opts.hasFlag("expected-version") || opts.expectedVersion < 1 || strings.TrimSpace(opts.reason) == "" {
		return mergeTrainFail(errOut, 2, "valid --item, positive --expected-version, and --reason required")
	}
	return runMergeTrainItemPost(opts, "/acp/v1/merge-train/items/"+opts.itemID+"/cancel", map[string]any{
		"expected_version": opts.expectedVersion,
		"reason":           opts.reason,
	}, out, errOut)
}

func runMergeTrainItemPost(opts mergeTrainCLIOptions, path string, payload map[string]any, out, errOut io.Writer) int {
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return mergeTrainFail(errOut, 2, err.Error())
	}
	token, err := loadDeliveryGroupOwnerToken(opts.tokenPath)
	if err != nil {
		return mergeTrainFail(errOut, 1, err.Error())
	}
	var detail domain.MergeTrainItemDetail
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, path, key, deliveryGroupClientTimeout, payload, &detail)
	if err != nil {
		return mergeTrainFail(errOut, 1, formatProjectError(err, key, false))
	}
	return printCommittedResult(out, errOut, "merge-train", strings.TrimSpace(string(raw)), detail.Item.ID, key)
}

func formatMergeTrainQueueText(v domain.MergeTrainQueueView) string {
	var lines []string
	lines = append(lines, fmt.Sprintf("Merge train (scope=%s, external_delivery_enabled=%t)", v.RuntimeDeliveryScope, v.RuntimeExternalDeliveryEnabled))
	if v.FrozenByItemID != "" {
		lines = append(lines, "Queue frozen by unknown merge intent on item: "+v.FrozenByItemID)
	}
	for _, p := range v.Plans {
		status := "план не принят"
		if p.PlanAccepted {
			status = "план принят"
		}
		target := p.TargetBranch
		if target == "" {
			target = v.TargetBranch
		}
		if target == "" {
			target = domain.DefaultDeliveryTargetBranch
		}
		lines = append(lines, fmt.Sprintf("Plan %s: %d из %d в %s (%s, final_check_passed=%t)", p.GroupID, p.MergedTasks, p.TotalTasks, sanitizeOutcomeInline(target), status, p.FinalCheckPassed))
	}
	if len(v.Items) == 0 {
		lines = append(lines, "Items: (empty)")
		return strings.Join(lines, "\n")
	}
	for _, it := range v.Items {
		label := domain.FormatMergeTrainBoardLabel(it)
		lines = append(lines, fmt.Sprintf("#%d %s [%s -> %s] %s | base=%s | ci=%s | timings(dev=%dms chk=%dms rev=%dms ci=%dms wait=%dms)",
			it.QueuePosition, it.ID, it.State, sanitizeOutcomeInline(it.TargetBranch), sanitizeOutcomeInline(label),
			shortSHA(it.BaseRevision), string(it.CIStatus),
			it.Timings.DevMS, it.Timings.LocalChecksMS, it.Timings.ReviewMS, it.Timings.CIMS, it.Timings.QueueWaitMS))
	}
	return strings.Join(lines, "\n")
}

func formatMergeTrainItemDetailText(d domain.MergeTrainItemDetail) string {
	it := d.Item
	lines := []string{
		fmt.Sprintf("Item: %s (v%d) | Project: %s | Request: %s (rev #%d)", it.ID, it.Version, it.ProjectID, it.CurrentRequestID, it.RevisionSeq),
		fmt.Sprintf("State: %s | Position: %d | Target: %s | Branch: %s", it.State, it.QueuePosition, sanitizeOutcomeInline(it.TargetBranch), sanitizeOutcomeInline(it.DeliveryBranch)),
		fmt.Sprintf("Summary: %s", sanitizeOutcomeInline(domain.FormatMergeTrainBoardLabel(it))),
		fmt.Sprintf("Revisions: base=%s source=%s assembled=%s merged=%s", shortSHA(it.BaseRevision), shortSHA(it.SourceRequestRevision), shortSHA(it.AssembledRevision), shortSHA(it.MergedRevision)),
		fmt.Sprintf("MR: %s (%s) %s | CI: %s", sanitizeOutcomeInline(it.MRIID), it.MRState, sanitizeOutcomeInline(it.MRURL), it.CIStatus),
		fmt.Sprintf("Verification: checks=%t review_required=%t review=%t epic_required=%t epic_check=%t epic_review=%t",
			it.ChecksPassed, it.ReviewRequired, it.ReviewPassed, it.EpicCheckRequired, it.EpicCheckPassed, it.EpicReviewPassed),
		fmt.Sprintf("Timings (ms): dev=%d local_checks=%d review=%d ci=%d queue_wait=%d",
			it.Timings.DevMS, it.Timings.LocalChecksMS, it.Timings.ReviewMS, it.Timings.CIMS, it.Timings.QueueWaitMS),
	}
	if d.PlanProgress != nil {
		target := d.PlanProgress.TargetBranch
		if target == "" {
			target = it.TargetBranch
		}
		if target == "" {
			target = domain.DefaultDeliveryTargetBranch
		}
		lines = append(lines, fmt.Sprintf("Plan %s: %d из %d в %s (plan_accepted=%t)", d.PlanProgress.GroupID, d.PlanProgress.MergedTasks, d.PlanProgress.TotalTasks, sanitizeOutcomeInline(target), d.PlanProgress.PlanAccepted))
	}
	if d.Recovery != nil {
		lines = append(lines, fmt.Sprintf("Recovery required: intent=%s action=%s reason=%s freezes_queue=%t", d.Recovery.IntentID, d.Recovery.Action, d.Recovery.UnknownReason, d.Recovery.FreezesQueue))
	}
	return strings.Join(lines, "\n")
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	if s == "" {
		return "-"
	}
	return s
}
