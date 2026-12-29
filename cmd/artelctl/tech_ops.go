package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

const requestTechOpsUsage = "Usage: artelctl requests tech-ops <list|run|retry> [flags]\n" +
	"  list   --request UUID [--endpoint URL] [--token-file PATH | --agent-file PATH]\n" +
	"  run    --request UUID --card UUID --expected-version N --revision SHA --kind candidate_check|candidate_review [--profile NAME] [--request-id UUID]\n" +
	"  retry  --request UUID --op UUID [--request-id UUID]"

func runRequestTechOps(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return resultFail(errOut, "requests", 2, requestTechOpsUsage)
	}
	sub := args[0]
	if sub == "--help" || sub == "-h" {
		return printOutput(out, requestTechOpsUsage)
	}
	switch sub {
	case "list":
		return runRequestTechOpsList(args[1:], out, errOut)
	case "run":
		return runRequestTechOpsRun(args[1:], out, errOut)
	case "retry":
		return runRequestTechOpsRetry(args[1:], out, errOut)
	default:
		return resultFail(errOut, "requests", 2, requestTechOpsUsage)
	}
}

func runRequestTechOpsList(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("artelctl requests tech-ops list", flag.ContinueOnError)
	fs.SetOutput(errOut)
	reqID := ""
	c := &requestCLI{method: http.MethodGet, path: "/acp/v1/requests/{request}/tech-ops", ids: map[string]*string{"request": &reqID}}
	fs.StringVar(&c.endpoint, "endpoint", "", "local daemon URL")
	fs.StringVar(&c.token, "token-file", "", "private owner credential")
	fs.StringVar(&c.agentFile, "agent-file", "", "private assignment credential")
	fs.StringVar(&reqID, "request", "", "request UUID")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return 2
	}
	if err := c.validateOptions("tech-ops", fs); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	client, err := c.client()
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	defer closeResultClient(client)
	if err := c.prepare(); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	var data json.RawMessage
	if err := client.request(http.MethodGet, c.path, "", nil, &data); err != nil {
		var status resultHTTPStatus
		if errors.As(err, &status) {
			return resultFail(errOut, "requests", 1, fmt.Sprintf("API rejected operation (HTTP %d)", status))
		}
		return resultFail(errOut, "requests", 1, err.Error())
	}
	return printOutput(out, strings.TrimSpace(string(data)))
}

func runRequestTechOpsRun(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("artelctl requests tech-ops run", flag.ContinueOnError)
	fs.SetOutput(errOut)
	reqID := ""
	var cardID, revision, kind, profile, expectedVerStr string
	c := &requestCLI{method: http.MethodPost, path: "/acp/v1/requests/{request}/tech-ops", ids: map[string]*string{"request": &reqID}}
	fs.StringVar(&c.endpoint, "endpoint", "", "local daemon URL")
	fs.StringVar(&c.token, "token-file", "", "private owner credential")
	fs.StringVar(&c.agentFile, "agent-file", "", "private assignment credential")
	fs.StringVar(&c.key, "request-id", "", "idempotency UUID")
	fs.StringVar(&reqID, "request", "", "request UUID")
	fs.StringVar(&cardID, "card", "", "card UUID")
	fs.StringVar(&expectedVerStr, "expected-version", "", "expected card version")
	fs.StringVar(&revision, "revision", "", "full candidate commit SHA")
	fs.StringVar(&kind, "kind", "", "candidate_check or candidate_review")
	fs.StringVar(&profile, "profile", "", "optional delivery_checks profile name for candidate_check")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return 2
	}
	if err := c.validateOptions("tech-ops", fs); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	expectedVer, err := strconv.ParseInt(expectedVerStr, 10, 64)
	if err != nil || expectedVer < 1 || !validCanonicalID(cardID) || !domain.ValidGitRevision(revision) || !domain.ValidTechOpKind(domain.TechOpKind(kind)) {
		return resultFail(errOut, "requests", 2, "valid --card, --expected-version, --revision, and --kind required")
	}
	profileSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "profile" {
			profileSet = true
		}
	})
	if profileSet {
		if domain.TechOpKind(kind) != domain.TechOpKindCandidateCheck {
			return resultFail(errOut, "requests", 2, "--profile is only supported for candidate_check")
		}
		if profile == "" || strings.TrimSpace(profile) != profile {
			return resultFail(errOut, "requests", 2, "--profile must be non-empty without leading or trailing whitespace")
		}
	}
	client, err := c.client()
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	defer closeResultClient(client)
	client.allowAccepted = true
	if err := c.prepare(); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	body := domain.CreateTechOpInput{
		CardID:          cardID,
		ExpectedVersion: expectedVer,
		Revision:        revision,
		Kind:            domain.TechOpKind(kind),
		Profile:         profile,
	}
	var data json.RawMessage
	if err := client.request(http.MethodPost, c.path, c.key, body, &data); err != nil {
		var status resultHTTPStatus
		if errors.As(err, &status) {
			return resultFail(errOut, "requests", 1, fmt.Sprintf("API rejected operation (HTTP %d)", status))
		}
		return resultFail(errOut, "requests", 1, err.Error())
	}
	return printOutput(out, strings.TrimSpace(string(data)))
}

func runRequestTechOpsRetry(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("artelctl requests tech-ops retry", flag.ContinueOnError)
	fs.SetOutput(errOut)
	reqID := ""
	opID := ""
	c := &requestCLI{
		method: http.MethodPost,
		path:   "/acp/v1/requests/{request}/tech-ops/{op}/retry",
		ids:    map[string]*string{"request": &reqID, "op": &opID},
	}
	fs.StringVar(&c.endpoint, "endpoint", "", "local daemon URL")
	fs.StringVar(&c.token, "token-file", "", "private owner credential")
	fs.StringVar(&c.agentFile, "agent-file", "", "private assignment credential")
	fs.StringVar(&c.key, "request-id", "", "idempotency UUID")
	fs.StringVar(&reqID, "request", "", "request UUID")
	fs.StringVar(&opID, "op", "", "technical operation UUID")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return 2
	}
	if err := c.validateOptions("tech-ops", fs); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	client, err := c.client()
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	defer closeResultClient(client)
	client.allowAccepted = true
	if err := c.prepare(); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	var data json.RawMessage
	if err := client.request(http.MethodPost, c.path, c.key, map[string]any{}, &data); err != nil {
		var status resultHTTPStatus
		if errors.As(err, &status) {
			return resultFail(errOut, "requests", 1, fmt.Sprintf("API rejected operation (HTTP %d)", status))
		}
		return resultFail(errOut, "requests", 1, err.Error())
	}
	return printOutput(out, strings.TrimSpace(string(data)))
}
