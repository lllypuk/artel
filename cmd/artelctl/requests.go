package main

import (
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
	"create":         {"POST", "", "project_id goal delivery_goal_id epic_key"},
	"list":           {"GET", "", "project_id after limit"},
	"show":           {"GET", "/{request}", ""},
	"start":          {"POST", "/{request}/start", ""},
	"close":          {"POST", "/{request}/close", "revision verification summary card_versions"},
	"request-review": {"POST", "/{request}/reviews", "revision verification card_versions retry_of"},
	"reviews":        {"GET", "/{request}/reviews", "after limit"},
	"review":         {"GET", "/{request}/reviews/{review}", ""},
	"result":         {"GET", "/{request}/result", ""},
	"credential":     {"GET", "/{request}/credentials/{participant}", ""},
	"add-card":       {"POST", "/{request}/cards", "title depends_on consultation"},
	"cards":          {"GET", "/{request}/cards", "after limit"},
	"card":           {"GET", "/{request}/cards/{card}", ""},
	"approve-card":   {"POST", "/{request}/cards/{card}/approve", "expected_version reason title depends_on"},
	"move":           {"POST", "/{request}/cards/{card}/transition", "state expected_version reason revision"},
	"transitions":    {"GET", "/{request}/cards/{card}/transitions", "after limit"},
	"message":        {"POST", "/{request}/channel", "recipient text"},
	"channel":        {"GET", "/{request}/channel", "after limit"},
	"ask":            {"POST", "/{request}/decisions", "question scope options recommendation"},
	"decisions":      {"GET", "/{request}/decisions", "after limit"},
	"answer":         {"POST", "/{request}/decisions/{decision}/answer", "choice"},
}

const requestsUsage = "artelctl requests create|list|show|start|close|request-review|reviews|review|result|external-completion|close-external|credential|add-card|cards|card|approve-card|move|transitions|message|channel|plan|save-plan|epic-publish|epic-channel|epic-ack|ask|decisions|answer|events|watch|delivery-policy|deliveries|delivery|delivery-resolve [flags]\nRun artelctl requests COMMAND --help for its options."

type requestCLI struct {
	method, path, endpoint, token, agentFile, key, output, format string
	ids                                                           map[string]*string
	body                                                          map[string]any
	query                                                         url.Values
	clearDependsOn                                                bool
	clearDependsOnSet                                             bool
	dependsOnSet                                                  bool
}

func (c *requestCLI) addField(fs *flag.FlagSet, field string) {
	name := strings.ReplaceAll(field, "_", "-")
	if field == "project_id" {
		name = "project"
	}
	if field == "card_versions" {
		name = "card-version"
	}
	if field == "options" {
		name = "option"
	}
	if field == "consultation" {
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
		if c.method == "GET" {
			c.query.Set(field, value)
			return nil
		}
		switch field {
		case "options", "depends_on", "card_versions":
			if field == "depends_on" {
				c.dependsOnSet = true
			}
			values, _ := c.body[field].([]string)
			c.body[field] = append(values, value)
		case "expected_version":
			v, err := strconv.ParseInt(value, 10, 64)
			if err != nil || v < 1 {
				return errors.New("positive version required")
			}
			c.body[field] = v
		case "epic_key":
			if !domain.ValidEpicKey(value) {
				return errors.New("invalid epic_key")
			}
			c.body[field] = value
		default:
			c.body[field] = value
		}
		return nil
	})
}

func addExpectedEpicVersion(fs *flag.FlagSet, set func(int64)) {
	fs.Func("expected-epic-version", "epic_work.version observed before work (required for managed requests without an ACP claim)", func(raw string) error {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 1 {
			return errors.New("positive --expected-epic-version required")
		}
		set(v)
		return nil
	})
}

func requestFlags(command string, spec requestCommand, errOut io.Writer) (*flag.FlagSet, *requestCLI) {
	fs := flag.NewFlagSet("artelctl requests "+command, flag.ContinueOnError)
	fs.SetOutput(errOut)
	c := &requestCLI{method: spec.method, path: "/acp/v1/requests" + spec.path, ids: map[string]*string{}, body: map[string]any{}, query: url.Values{}}
	fs.StringVar(&c.endpoint, "endpoint", "", "local daemon URL (owner mode defaults to ARTEL_ENDPOINT or local discovery)")
	fs.StringVar(&c.token, "token-file", "", "private owner credential (owner mode defaults to ARTEL_TOKEN_FILE or XDG owner token)")
	fs.StringVar(&c.agentFile, "agent-file", "", "private assignment credential (defaults to ARTEL_REQUEST_CREDENTIAL_FILE)")
	if c.method == "POST" {
		fs.StringVar(&c.key, "request-id", "", "idempotency UUID for this mutation")
		if command != "create" && command != "answer" {
			addExpectedEpicVersion(fs, func(v int64) { c.body["expected_epic_version"] = v })
		}
	}
	if command == "credential" {
		fs.StringVar(&c.output, "output", "", "new private assignment credential file")
	}
	if command == "result" {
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
	for _, id := range []string{"request", "card", "decision", "participant", "review"} {
		if strings.Contains(c.path, "{"+id+"}") {
			c.ids[id] = fs.String(id, "", id+" identifier")
		}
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
	for id, value := range c.ids {
		if !validCanonicalID(*value) && (id != "participant" || *value != domain.Coordinator) {
			return errors.New("invalid " + id + " identifier")
		}
		c.path = strings.ReplaceAll(c.path, "{"+id+"}", *value)
	}
	if c.method == "POST" {
		key, err := resultKey(c.key)
		c.key = key
		return err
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
	if command == "result" && !validOutputFormat(c.format) {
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

func requests(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return resultFail(errOut, "requests", 2, requestsUsage)
	}
	command := args[0]
	if command == "--help" || command == "-h" {
		return printOutput(out, requestsUsage)
	}
	if command == "close-external" {
		return runRequestCloseExternal(args[1:], out, errOut)
	}
	if command == "external-completion" {
		return runRequestExternalCompletion(args[1:], out, errOut)
	}
	if command == "events" {
		return requestEventsCommand(args[1:], out, errOut)
	}
	if command == "watch" {
		return requestWatchCommand(args[1:], out, errOut)
	}
	if command == "delivery-policy" {
		return runRequestsDeliveryPolicy(args[1:], out, errOut)
	}
	if command == "deliveries" {
		return runRequestsDeliveries(args[1:], out, errOut)
	}
	if command == "delivery" {
		return runRequestsDeliveryShow(args[1:], out, errOut)
	}
	if command == "delivery-resolve" {
		return runRequestsDeliveryResolve(args[1:], out, errOut)
	}
	if command == "plan" {
		return runRequestPlan(args[1:], out, errOut)
	}
	if command == "save-plan" {
		return runRequestSavePlan(args[1:], out, errOut)
	}
	if command == "epic-publish" {
		return runRequestEpicPublish(args[1:], out, errOut)
	}
	if command == "epic-channel" {
		return runRequestEpicChannel(args[1:], out, errOut)
	}
	if command == "epic-ack" {
		return runRequestEpicAck(args[1:], out, errOut)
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
	switch command {
	case "start", "move", "close", "request-review":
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
	if c.method == "POST" {
		var record struct{ ID string }
		if err := json.Unmarshal(data, &record); err != nil || !validCanonicalID(record.ID) {
			return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+c.key)
		}
		return printCommittedResult(out, errOut, "requests", string(data), record.ID, c.key)
	}
	if command == "result" && c.format == outputFormatText {
		var outcome domain.RequestOutcome
		if err := decodeOutcomeJSON(data, &outcome); err != nil {
			return resultFail(errOut, "requests", 1, "invalid API response")
		}
		return printOutput(out, formatRequestOutcomeText(&outcome))
	}
	return printOutput(out, string(data))
}
