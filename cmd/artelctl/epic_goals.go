package main

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

const epicUsage = `Usage: artelctl epic-goals create|propose|research|show|decide --project UUID [flags]
  create    Record --brief TEXT [--epic-key KEY] without starting work
  propose   Append --file JSON (including expected_version, initially 0) to --goal UUID
  research  Queue one isolated coordinator research attempt for --goal UUID --expected-version N
  show      Read --goal UUID with version diffs, decisions, requests, plans and research [--after CURSOR]
  decide    Record --decision approved|changes_requested|deferred|rejected for --goal UUID --expected-version N [--comment TEXT]
Owner only. Reuse --request-id UUID and identical inputs to retry a mutation.`

type epicOptions struct {
	endpoint, tokenPath, project, goal, key, brief, epicKey, file, decision, comment string
	version                                                                          int64
	versionSet                                                                       bool
	after                                                                            string
}

func (o *epicOptions) flags(command string, out io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("artelctl epic-goals "+command, flag.ContinueOnError)
	fs.SetOutput(out)
	fs.StringVar(&o.endpoint, "endpoint", defaultDeliveryGroupEndpoint(), "local daemon URL")
	fs.StringVar(&o.tokenPath, "token-file", "", "owner token file")
	fs.StringVar(&o.project, "project", "", "project UUID")
	if command != "show" {
		fs.StringVar(&o.key, "request-id", "", "idempotency UUID")
	}
	if command != "create" {
		fs.StringVar(&o.goal, "goal", "", "goal UUID")
	}
	switch command {
	case "show":
		fs.StringVar(&o.after, "after", "", "next_after from the preceding history page")
	case "create":
		fs.StringVar(&o.brief, "brief", "", "requested goal")
		fs.StringVar(&o.epicKey, "epic-key", "", "optional channel")
	case "propose":
		fs.StringVar(&o.file, "file", "", "proposal JSON file")
	case "research":
		o.version = -1
		fs.Int64Var(&o.version, "expected-version", -1, "exact goal version (0 for initial proposal)")
	case "decide":
		fs.StringVar(&o.decision, "decision", "", "approved, changes_requested, deferred or rejected")
		fs.Int64Var(&o.version, "expected-version", 0, "exact proposal version")
		fs.StringVar(&o.comment, "comment", "", "decision comment")
	}
	return fs
}

func (o epicOptions) payload(command string) (string, any, any, error) {
	path := "/acp/v1/projects/" + o.project + "/epic-goals"
	if command != "create" {
		path += "/" + o.goal
	}
	switch command {
	case "create":
		payload := map[string]string{"brief": o.brief}
		if o.epicKey != "" {
			payload["epic_key"] = o.epicKey
		}
		return path, payload, &domain.EpicGoal{}, nil
	case "show":
		if o.after != "" {
			path += "?after=" + url.QueryEscape(o.after)
		}
		return path, nil, &domain.EpicGoalView{}, nil
	case "decide":
		if o.version < 1 || !domain.ValidEpicGoalDecision(domain.EpicGoalDecisionKind(o.decision)) {
			return "", nil, nil, errors.New("valid decision and positive expected-version required")
		}
		return path + "/decisions", map[string]any{"expected_version": o.version, "decision": o.decision, "comment": o.comment}, &domain.EpicGoalDecision{}, nil
	case "research":
		if !o.versionSet || o.version < 0 {
			return "", nil, nil, errors.New("non-negative --expected-version required (use 0 for initial proposal)")
		}
		return path + "/research", map[string]any{"expected_version": o.version}, &domain.EpicResearchAttempt{}, nil
	case "propose":
		// #nosec G304 -- Explicit local file selected by the owner.
		f, err := os.Open(o.file)
		if err != nil {
			return "", nil, nil, errors.New("cannot open proposal file")
		}
		defer func() { _ = f.Close() }()
		const limit = 256 * 1024
		data, err := io.ReadAll(io.LimitReader(f, limit+1))
		if err != nil || len(data) > limit || !utf8.Valid(data) || !json.Valid(data) {
			return "", nil, nil, errors.New("invalid or oversized proposal JSON")
		}
		return path + "/proposals", json.RawMessage(data), &domain.EpicGoalVersion{}, nil
	default:
		return "", nil, nil, errors.New("unknown command")
	}
}

func epicGoalsCmd(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return resultFail(errOut, "epic-goals", 2, epicUsage)
	}
	return runEpicCommand(args[0], args[1:], out, errOut)
}

func (o epicOptions) validateFlags(cmd string) string {
	if local.Endpoint(o.endpoint) != nil || !validCanonicalID(o.project) || (cmd != "create" && !validCanonicalID(o.goal)) {
		return "local endpoint and canonical IDs required"
	}
	if cmd == "research" && (!o.versionSet || o.version < 0) {
		return "non-negative --expected-version required (use 0 for initial proposal)"
	}
	return ""
}

func epicGoalClientTimeout(cmd string) time.Duration {
	if cmd == "research" {
		return app.WorkspaceTimeout + 10*time.Second
	}
	return projectDefaultClientTimeout
}

func runEpicCommand(cmd string, args []string, out, errOut io.Writer) int {
	switch cmd {
	case "--help", "-h":
		return printOutput(out, epicUsage)
	case "create", "propose", "research", "show", "decide":
	default:
		return resultFail(errOut, "epic-goals", 2, epicUsage)
	}
	var o epicOptions

	fs := o.flags(cmd, io.Discard)
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(out)
		fs.Usage()
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return resultFail(errOut, "epic-goals", 2, "invalid options")
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "expected-version" {
			o.versionSet = true
		}
	})
	if hasEmptyEndpointFlag(fs) {
		return resultFail(errOut, "epic-goals", 2, "invalid loopback endpoint")
	}
	if msg := o.validateFlags(cmd); msg != "" {
		return resultFail(errOut, "epic-goals", 2, msg)
	}
	token, err := loadDeliveryGroupOwnerToken(o.tokenPath)
	if err != nil {
		return resultFail(errOut, "epic-goals", 1, err.Error())
	}
	path, body, dest, err := o.payload(cmd)
	if err != nil {
		return resultFail(errOut, "epic-goals", 2, err.Error())
	}
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
		o.key, err = resultKey(o.key)
		if err != nil {
			return resultFail(errOut, "epic-goals", 2, err.Error())
		}
	}
	raw, err := doProjectRequest(o.endpoint, token, method, path, o.key, epicGoalClientTimeout(cmd), body, dest)
	if err != nil {
		return resultFail(errOut, "epic-goals", 1, formatProjectError(err, o.key, false))
	}
	text := strings.TrimSpace(string(raw))
	if body == nil {
		return printOutput(out, text)
	}
	if g, ok := dest.(*domain.EpicGoal); ok {
		o.goal = g.ID
	}
	return printCommittedResult(out, errOut, "epic-goals", text, o.goal, o.key)
}
