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
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

const epicUsage = `Usage: artelctl epic-goals create|propose|show|decide --project UUID [flags]
  create   Record --brief TEXT [--epic-key KEY] without starting work
  propose  Append --file JSON (including expected_version, initially 0) to --goal UUID
  show     Read --goal UUID with version diffs, decisions, requests and plans [--after CURSOR]
  decide   Record --decision approved|changes_requested|deferred|rejected for --goal UUID --expected-version N [--comment TEXT]
Owner only. Reuse --request-id UUID and identical inputs to retry a mutation.`

type epicOptions struct {
	endpoint, tokenPath, project, goal, key, brief, epicKey, file, decision, comment string
	version                                                                          int64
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

func runEpicCommand(cmd string, args []string, out, errOut io.Writer) int {
	switch cmd {
	case "--help", "-h":
		return printOutput(out, epicUsage)
	case "create", "propose", "show", "decide":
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
	if local.Endpoint(o.endpoint) != nil || !validCanonicalID(o.project) || (cmd != "create" && !validCanonicalID(o.goal)) {
		return resultFail(errOut, "epic-goals", 2, "local endpoint and canonical IDs required")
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
	raw, err := doProjectRequest(o.endpoint, token, method, path, o.key, projectDefaultClientTimeout, body, dest)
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
