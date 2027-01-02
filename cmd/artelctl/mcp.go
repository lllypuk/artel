package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/jsonwire"
	"github.com/lllypuk/artel/internal/local"
)

const mcpUsage = "Usage: artelctl mcp (--endpoint URL --agent-file PATH | --probe-file PATH) [--status-file PATH]"

const (
	mcpProtocolVersion  = "2025-11-25"
	mcpMaxFrameBytes    = 2 * 1024 * 1024
	mcpMaxResponseBytes = 32 * 1024 * 1024
)

var (
	mcpMaxBatchItems         = 64
	mcpMaxBatchResponseBytes = mcpMaxResponseBytes
)

type mcpRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpToolSpec struct {
	Name                string
	Description         string
	Method              string
	PathSuffix          string
	CoordinatorOnly     bool
	DirectDeveloperOnly bool
	LongTimeout         bool
	Schema              map[string]any
	AllowedArgs         map[string]struct{}
}

type mcpToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type mcpContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpToolCallResult struct {
	Content []mcpContentBlock `json:"content"`
	IsError bool              `json:"isError,omitempty"`
}

const mcpBridgeStatusMarker = "artel_mcp_status_v1"

type mcpBridgeStatus struct {
	Marker      string `json:"marker"`
	Started     bool   `json:"started"`
	Initialized bool   `json:"initialized"`
	ToolsListed bool   `json:"tools_listed"`
	ToolCalls   int    `json:"tool_calls"`
}

type mcpStatusWriter struct {
	path    string
	status  mcpBridgeStatus
	created bool
}

func isExistingArtelMCPStatusFile(path string) bool {
	raw, err := local.ReadPrivateFile(path)
	if err != nil {
		return false
	}
	var st mcpBridgeStatus
	return json.Unmarshal(raw, &st) == nil && st.Marker == mcpBridgeStatusMarker && st.Started
}

func newMCPStatusWriter(path string) *mcpStatusWriter {
	if path == "" {
		return nil
	}
	w := &mcpStatusWriter{
		path:   path,
		status: mcpBridgeStatus{Marker: mcpBridgeStatusMarker, Started: true},
	}
	w.flush()
	return w
}

func (w *mcpStatusWriter) flush() {
	if w == nil || w.path == "" {
		return
	}
	raw, err := json.Marshal(w.status)
	if err != nil {
		return
	}
	if !w.created {
		// Create exclusively on first write; only replace an existing file if it
		// already carries our own turn MCP status marker (for example, when a
		// replacement bridge starts on session/load -> session/new fallback).
		if err := local.WritePrivateFile(w.path, raw, false); err != nil {
			if !isExistingArtelMCPStatusFile(w.path) || local.WritePrivateFile(w.path, raw, true) != nil {
				w.path = ""
				return
			}
		}
		w.created = true
		return
	}
	_ = local.WritePrivateFile(w.path, raw, true)
}

func (w *mcpStatusWriter) recordMethod(method string) {
	if w == nil {
		return
	}
	switch method {
	case "initialize":
		w.status.Initialized = true
	case "tools/list":
		w.status.ToolsListed = true
	case "tools/call":
		w.status.ToolCalls++
	default:
		return
	}
	w.flush()
}

func mcpCmd(args []string, in io.Reader, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("artelctl mcp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var endpoint, agentFile, probeFile, statusFile string
	fs.StringVar(&endpoint, "endpoint", "", "local loopback arteld URL")
	fs.StringVar(&agentFile, "agent-file", "", "private per-turn assignment claim credential file")
	fs.StringVar(&probeFile, "probe-file", "", "private smoke probe config file (probe-only mode, mutually exclusive with --endpoint/--agent-file)")
	fs.StringVar(&statusFile, "status-file", "", "optional private status file for safe MCP lifecycle counters")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return printOutput(out, mcpUsage)
	} else if err != nil || fs.NArg() != 0 {
		return resultFail(errOut, "mcp", 2, mcpUsage)
	}
	endpoint = strings.TrimSpace(endpoint)
	agentFile = strings.TrimSpace(agentFile)
	probeFile = strings.TrimSpace(probeFile)
	statusFile = strings.TrimSpace(statusFile)
	if probeFile != "" {
		return runMCPProbeMode(in, out, errOut, endpoint, agentFile, probeFile, statusFile)
	}
	if endpoint == "" || local.Endpoint(endpoint) != nil {
		return resultFail(errOut, "mcp", 2, "invalid loopback endpoint")
	}
	if agentFile == "" {
		return resultFail(errOut, "mcp", 2, "private assignment credential required")
	}
	if statusFile != "" && !filepath.IsAbs(statusFile) {
		return resultFail(errOut, "mcp", 2, "status-file must be an absolute path")
	}
	if statusFile != "" && filepath.Clean(statusFile) == filepath.Clean(agentFile) {
		return resultFail(errOut, "mcp", 2, "status-file must differ from agent-file")
	}
	client, grant, err := newMCPClaimClient(endpoint, agentFile)
	if err != nil {
		return resultFail(errOut, "mcp", 1, err.Error())
	}
	defer closeResultClient(client)
	status := newMCPStatusWriter(statusFile)
	if err := serveMCPStdioWithStatus(in, out, client, grant, status); err != nil {
		return resultFail(errOut, "mcp", 1, "MCP stdio transport failed")
	}
	return 0
}

func runMCPProbeMode(in io.Reader, out, errOut io.Writer, endpoint, agentFile, probeFile, statusFile string) int {
	if endpoint != "" || agentFile != "" {
		return resultFail(errOut, "mcp", 2, "probe-file cannot be combined with --endpoint or --agent-file")
	}
	if statusFile != "" && (!filepath.IsAbs(statusFile) || filepath.Clean(statusFile) == filepath.Clean(probeFile)) {
		return resultFail(errOut, "mcp", 2, "status-file must be an absolute path distinct from probe-file")
	}
	cfg, err := loadMCPSmokeProbeConfig(probeFile)
	if err != nil {
		return resultFail(errOut, "mcp", 1, err.Error())
	}
	if statusFile != "" && filepath.Clean(statusFile) == filepath.Clean(cfg.AckFile) {
		return resultFail(errOut, "mcp", 2, "status-file must differ from ack-file")
	}
	status := newMCPStatusWriter(statusFile)
	if err := serveMCPProbeStdio(in, out, cfg, status); err != nil {
		return resultFail(errOut, "mcp", 1, "MCP probe stdio transport failed")
	}
	return 0
}

func newMCPClaimClient(endpoint, agentFile string) (resultOwnerClient, app.RequestCredential, error) {
	var grant app.RequestCredential
	data, err := local.ReadPrivateFile(agentFile)
	if err != nil || json.Unmarshal(data, &grant) != nil ||
		!validCanonicalID(grant.RequestID) || len(grant.Token) != 64 ||
		(grant.Participant != domain.Coordinator && !validCanonicalID(grant.Participant)) ||
		!validCanonicalID(grant.Claim) {
		return resultOwnerClient{}, app.RequestCredential{}, errors.New("invalid assignment claim credential")
	}
	if grant.Daemon == nil {
		return resultOwnerClient{}, app.RequestCredential{}, errors.New("assignment credential has no verified daemon identity")
	}
	conn, err := local.PinnedDaemon(endpoint, *grant.Daemon)
	if err != nil {
		return resultOwnerClient{}, app.RequestCredential{}, err
	}
	client := newAuthenticatedClient(conn, grant.Token)
	client.participant = grant.Participant
	client.claim = grant.Claim
	return client, grant, nil
}

func serveMCPStdio(in io.Reader, out io.Writer, client resultOwnerClient, grant app.RequestCredential) error {
	return serveMCPStdioWithStatus(in, out, client, grant, nil)
}

func serveMCPStdioWithStatus(in io.Reader, out io.Writer, client resultOwnerClient, grant app.RequestCredential, status *mcpStatusWriter) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), mcpMaxFrameBytes)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if !utf8.Valid(line) {
			if err := enc.Encode(mcpRPCResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &mcpRPCError{Code: -32700, Message: "Parse error"},
			}); err != nil {
				return err
			}
			continue
		}
		if line[0] == '[' {
			if err := handleMCPBatchLine(enc, client, grant, status, line); err != nil {
				return err
			}
			continue
		}
		if resp, send, _ := handleMCPSingleMessage(client, grant, status, line); send {
			if err := enc.Encode(resp); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}

func handleMCPBatchLine(enc *json.Encoder, client resultOwnerClient, grant app.RequestCredential, status *mcpStatusWriter, line []byte) error {
	var rawItems []json.RawMessage
	if err := json.Unmarshal(line, &rawItems); err != nil {
		return enc.Encode(mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &mcpRPCError{Code: -32700, Message: "Parse error"},
		})
	}
	if len(rawItems) == 0 || len(rawItems) > mcpMaxBatchItems {
		return enc.Encode(mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &mcpRPCError{Code: -32600, Message: "Invalid Request"},
		})
	}
	encoded := make([]json.RawMessage, 0, len(rawItems))
	totalBytes := 2 // surrounding "[]"
	budgetExhausted := false
	for _, raw := range rawItems {
		trimmed := bytes.TrimSpace(raw)
		if budgetExhausted {
			if resp, send := mcpBatchSkippedResponse(trimmed); send {
				if b, err := json.Marshal(resp); err == nil {
					encoded = append(encoded, b)
				}
			}
			continue
		}
		resp, send, isMutation := handleMCPSingleMessage(client, grant, status, trimmed)
		if !send {
			continue
		}
		b, err := json.Marshal(resp)
		if err != nil {
			return err
		}
		if totalBytes+len(b)+1 > mcpMaxBatchResponseBytes {
			budgetExhausted = true
			if !isMutation {
				b, err = json.Marshal(mcpBatchLimitResponse(resp.ID))
				if err != nil {
					return err
				}
			}
		}
		totalBytes += len(b) + 1
		encoded = append(encoded, b)
	}
	if len(encoded) == 0 {
		return nil
	}
	return enc.Encode(encoded)
}

func mcpBatchLimitResponse(id json.RawMessage) mcpRPCResponse {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return mcpRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &mcpRPCError{Code: -32000, Message: "Batch response size limit exceeded"},
	}
}

func mcpBatchSkippedResponse(raw []byte) (mcpRPCResponse, bool) {
	req, hasID, errResp := parseMCPRawRequest(raw)
	if errResp != nil {
		return *errResp, true
	}
	if !hasID {
		return mcpRPCResponse{}, false
	}
	return mcpBatchLimitResponse(req.ID), true
}

func parseMCPRawRequest(raw []byte) (mcpRPCRequest, bool, *mcpRPCResponse) {
	fields, parseErr := decodeStrictJSONObject(raw)
	if parseErr != nil {
		code, msg := -32700, "Parse error"
		if errors.Is(parseErr, errMCPDuplicateKey) || errors.Is(parseErr, errMCPNotObject) {
			code, msg = -32600, "Invalid Request"
		}
		return mcpRPCRequest{}, false, &mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &mcpRPCError{Code: code, Message: msg},
		}
	}
	req, hasID, valid := parseMCPRPCEnvelope(fields)
	if !valid {
		return mcpRPCRequest{}, false, &mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &mcpRPCError{Code: -32600, Message: "Invalid Request"},
		}
	}
	return req, hasID, nil
}

func handleMCPSingleMessage(client resultOwnerClient, grant app.RequestCredential, status *mcpStatusWriter, raw []byte) (mcpRPCResponse, bool, bool) {
	req, hasID, errResp := parseMCPRawRequest(raw)
	if errResp != nil {
		return *errResp, true, false
	}
	if !hasID {
		return mcpRPCResponse{}, false, false
	}
	status.recordMethod(req.Method)
	resp, isMutation := dispatchMCPRequest(client, grant, req)
	return resp, true, isMutation
}

func parseMCPRPCEnvelope(fields map[string]json.RawMessage) (mcpRPCRequest, bool, bool) {
	var req mcpRPCRequest
	if rawVer, ok := fields["jsonrpc"]; !ok || json.Unmarshal(rawVer, &req.JSONRPC) != nil || req.JSONRPC != "2.0" {
		return mcpRPCRequest{}, false, false
	}
	if rawMethod, ok := fields["method"]; !ok || json.Unmarshal(rawMethod, &req.Method) != nil || req.Method == "" {
		return mcpRPCRequest{}, false, false
	}
	if rawParams, ok := fields["params"]; ok {
		req.Params = rawParams
	}
	rawID, hasID := fields["id"]
	if !hasID {
		return req, false, true
	}
	if !validMCPRequestID(rawID) {
		return mcpRPCRequest{}, false, false
	}
	req.ID = rawID
	return req, true, true
}

func validMCPRequestID(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	if trimmed[0] == '"' {
		var s string
		return json.Unmarshal(trimmed, &s) == nil
	}
	if trimmed[0] == '-' || (trimmed[0] >= '0' && trimmed[0] <= '9') {
		if bytes.ContainsAny(trimmed, ".eE") {
			return false
		}
		var n int64
		return json.Unmarshal(trimmed, &n) == nil
	}
	return false
}

var (
	errMCPDuplicateKey = errors.New("duplicate JSON key")
	errMCPNotObject    = errors.New("JSON value is not an object")
)

func decodeStrictJSONObject(raw []byte) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !utf8.Valid(trimmed) {
		return nil, errors.New("invalid JSON object")
	}
	if trimmed[0] != '{' {
		if json.Valid(trimmed) {
			return nil, errMCPNotObject
		}
		return nil, errors.New("invalid JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, errors.New("expected JSON object")
	}
	out := make(map[string]json.RawMessage)
	seenFold := make(map[string]struct{})
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("invalid JSON key")
		}
		folded := strings.ToLower(key)
		if _, dup := seenFold[folded]; dup {
			return nil, fmt.Errorf("%w: %q", errMCPDuplicateKey, key)
		}
		seenFold[folded] = struct{}{}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		out[key] = val
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return nil, errors.New("invalid JSON object")
	}
	var trailing any
	if !errors.Is(dec.Decode(&trailing), io.EOF) {
		return nil, errors.New("trailing data after JSON object")
	}
	return out, nil
}

func dispatchMCPRequest(client resultOwnerClient, grant app.RequestCredential, req mcpRPCRequest) (mcpRPCResponse, bool) {
	if req.JSONRPC != "2.0" || req.Method == "" {
		return mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &mcpRPCError{Code: -32600, Message: "Invalid Request"},
		}, false
	}
	switch req.Method {
	case "initialize":
		return mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": negotiateMCPProtocolVersion(req.Params),
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "artel", "version": "1"},
			},
		}, false
	case "ping":
		return mcpRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}, false
	case "tools/list":
		return mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": mcpToolDefsForGrant(grant)},
		}, false
	case "tools/call":
		res, rpcErr, isMutation := handleMCPToolCall(client, grant, req.Params)
		if rpcErr != nil {
			return mcpRPCResponse{JSONRPC: "2.0", ID: req.ID, Error: rpcErr}, isMutation
		}
		return mcpRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: res}, isMutation
	default:
		return mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &mcpRPCError{Code: -32601, Message: "Method not found"},
		}, false
	}
}

func negotiateMCPProtocolVersion(rawParams json.RawMessage) string {
	var initParams struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(rawParams) > 0 && json.Unmarshal(rawParams, &initParams) == nil {
		switch initParams.ProtocolVersion {
		case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
			return initParams.ProtocolVersion
		}
	}
	return mcpProtocolVersion
}

func mcpToolDefsForGrant(grant app.RequestCredential) []mcpToolDef {
	isCoord := grant.Participant == domain.Coordinator
	isDirectDev := !isCoord && grant.ExecutionMode == domain.ExecutionModeDirect
	defs := make([]mcpToolDef, 0, len(mcpToolCatalog))
	for _, spec := range mcpToolCatalog {
		if spec.CoordinatorOnly && !isCoord {
			continue
		}
		if spec.DirectDeveloperOnly && !isDirectDev {
			continue
		}
		defs = append(defs, mcpToolDef{
			Name:        spec.Name,
			Description: spec.Description,
			InputSchema: spec.Schema,
		})
	}
	return defs
}

func lookupMCPTool(name, participant string) (mcpToolSpec, bool) {
	return lookupMCPToolWithMode(name, participant, "")
}

func lookupMCPToolWithMode(name, participant, executionMode string) (mcpToolSpec, bool) {
	isCoord := participant == domain.Coordinator
	isDirectDev := !isCoord && executionMode == domain.ExecutionModeDirect
	for _, spec := range mcpToolCatalog {
		if spec.Name != name {
			continue
		}
		if spec.CoordinatorOnly && !isCoord {
			return mcpToolSpec{}, false
		}
		if spec.DirectDeveloperOnly && !isDirectDev {
			return mcpToolSpec{}, false
		}
		return spec, true
	}
	return mcpToolSpec{}, false
}

func handleMCPToolCall(client resultOwnerClient, grant app.RequestCredential, rawParams json.RawMessage) (mcpToolCallResult, *mcpRPCError, bool) {
	pFields, err := decodeStrictJSONObject(rawParams)
	if err != nil {
		return mcpToolCallResult{}, &mcpRPCError{Code: -32602, Message: "Invalid params"}, false
	}
	var toolName string
	rawName, hasName := pFields["name"]
	if !hasName || json.Unmarshal(rawName, &toolName) != nil || strings.TrimSpace(toolName) == "" {
		return mcpToolCallResult{}, &mcpRPCError{Code: -32602, Message: "Invalid params"}, false
	}
	for k := range pFields {
		if k != "name" && k != "arguments" && k != "_meta" {
			return mcpToolCallResult{}, &mcpRPCError{Code: -32602, Message: "Invalid params"}, false
		}
	}
	spec, ok := lookupMCPToolWithMode(toolName, grant.Participant, grant.ExecutionMode)
	if !ok {
		return mcpToolErrorResult("forbidden", "tool is unavailable for this assignment"), nil, false
	}
	args, err := decodeMCPArguments(pFields["arguments"], spec.AllowedArgs)
	if err != nil {
		return mcpToolErrorResult("invalid_request", err.Error()), nil, false
	}
	path, key, body, err := buildMCPToolHTTP(spec, grant.RequestID, args)
	if err != nil {
		return mcpToolErrorResult("invalid_request", err.Error()), nil, false
	}
	return executeMCPToolHTTP(client, spec, grant.RequestID, path, key, body), nil, spec.Method == http.MethodPost
}

func decodeMCPArguments(raw json.RawMessage, allowed map[string]struct{}) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, errors.New("arguments must be a JSON object")
	}
	out, err := decodeStrictJSONObject(trimmed)
	if err != nil {
		return nil, err
	}
	for key := range out {
		if _, known := allowed[key]; !known {
			return nil, fmt.Errorf("unknown argument %q", key)
		}
	}
	return out, nil
}

func mcpArgString(args map[string]json.RawMessage, name string, required bool) (string, bool, error) {
	raw, ok := args[name]
	if !ok {
		if required {
			return "", false, fmt.Errorf("%s is required", name)
		}
		return "", false, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", false, fmt.Errorf("%s must not be null", name)
	}
	var v jsonwire.Text
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", false, fmt.Errorf("%s must be a valid UTF-8 string", name)
	}
	s := string(v)
	if required && s == "" {
		return "", false, fmt.Errorf("%s must be non-empty", name)
	}
	return s, true, nil
}

func mcpArgInt64(args map[string]json.RawMessage, name string, required bool) (int64, bool, error) {
	raw, ok := args[name]
	if !ok {
		if required {
			return 0, false, fmt.Errorf("%s is required", name)
		}
		return 0, false, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return 0, false, fmt.Errorf("%s must not be null", name)
	}
	var v int64
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, false, fmt.Errorf("%s must be an integer", name)
	}
	return v, true, nil
}

func mcpArgBool(args map[string]json.RawMessage, name string) (bool, bool, error) {
	raw, ok := args[name]
	if !ok {
		return false, false, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return false, false, fmt.Errorf("%s must not be null", name)
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return false, false, fmt.Errorf("%s must be a boolean", name)
	}
	return v, true, nil
}

func mcpArgStringSlice(args map[string]json.RawMessage, name string, required bool) ([]string, bool, error) {
	raw, ok := args[name]
	if !ok {
		if required {
			return nil, false, fmt.Errorf("%s is required", name)
		}
		return nil, false, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, false, fmt.Errorf("%s must not be null", name)
	}
	var rawTexts []jsonwire.Text
	if err := json.Unmarshal(raw, &rawTexts); err != nil || rawTexts == nil {
		return nil, false, fmt.Errorf("%s must be an array of valid UTF-8 strings", name)
	}
	v := make([]string, len(rawTexts))
	for i, item := range rawTexts {
		v[i] = string(item)
	}
	return v, true, nil
}

func mcpToolSupportsOptionalCard(name string) bool {
	switch name {
	case "artel_reviews", "artel_review", "artel_request_review", "artel_checks", "artel_run_checks":
		return true
	default:
		return false
	}
}

func buildMCPToolHTTP(spec mcpToolSpec, requestID string, args map[string]json.RawMessage) (string, string, any, error) {
	path := "/acp/v1/requests/" + requestID + spec.PathSuffix
	if mcpToolSupportsOptionalCard(spec.Name) {
		if card, ok, err := mcpArgString(args, "card", false); err != nil {
			return "", "", nil, err
		} else if ok && card != "" {
			if !validCanonicalID(card) {
				return "", "", nil, errors.New("invalid card identifier")
			}
			path = "/acp/v1/requests/" + requestID + "/cards/" + card + spec.PathSuffix
		}
	}
	if strings.Contains(path, "{card}") {
		card, _, err := mcpArgString(args, "card", true)
		if err != nil {
			return "", "", nil, err
		}
		if !validCanonicalID(card) {
			return "", "", nil, errors.New("invalid card identifier")
		}
		path = strings.ReplaceAll(path, "{card}", card)
	}
	if strings.Contains(path, "{review}") {
		review, _, err := mcpArgString(args, "review", true)
		if err != nil {
			return "", "", nil, err
		}
		if !validCanonicalID(review) {
			return "", "", nil, errors.New("invalid review identifier")
		}
		path = strings.ReplaceAll(path, "{review}", review)
	}
	if strings.Contains(path, "{op}") {
		opID, _, err := mcpArgString(args, "op", true)
		if err != nil {
			return "", "", nil, err
		}
		if !validCanonicalID(opID) {
			return "", "", nil, errors.New("invalid tech op identifier")
		}
		path = strings.ReplaceAll(path, "{op}", opID)
	}
	if spec.Method == http.MethodGet {
		q, err := buildMCPQuery(spec.Name, args)
		if err != nil {
			return "", "", nil, err
		}
		if encoded := q.Encode(); encoded != "" {
			path += "?" + encoded
		}
		return path, "", nil, nil
	}
	key, err := resolveMCPIdempotencyKey(args)
	if err != nil {
		return "", "", nil, err
	}
	body, err := buildMCPPostBody(spec.Name, args)
	if err != nil {
		return "", "", nil, err
	}
	return path, key, body, nil
}

func resolveMCPIdempotencyKey(args map[string]json.RawMessage) (string, error) {
	raw, present := args["idempotency_key"]
	if !present {
		return resultKey("")
	}
	var key string
	if err := json.Unmarshal(raw, &key); err != nil || !validCanonicalID(key) {
		return "", errors.New("idempotency_key must be a canonical UUID")
	}
	return key, nil
}

func mcpArgCursor(args map[string]json.RawMessage, name string) (string, bool, error) {
	raw, ok := args[name]
	if !ok {
		return "", false, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", false, fmt.Errorf("%s must not be null", name)
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		if n < 0 {
			return "", false, fmt.Errorf("%s must be non-negative", name)
		}
		return strconv.FormatInt(n, 10), true, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s == "" {
			return "", false, nil
		}
		parsed, err := strconv.ParseInt(s, 10, 64)
		if err != nil || parsed < 0 {
			return "", false, fmt.Errorf("%s must be a non-negative integer cursor", name)
		}
		return strconv.FormatInt(parsed, 10), true, nil
	}
	return "", false, fmt.Errorf("%s must be a non-negative integer cursor", name)
}

func appendMCPChecksQuery(q url.Values, args map[string]json.RawMessage) error {
	if rev, ok, err := mcpArgString(args, "revision", false); err != nil {
		return err
	} else if ok && rev != "" {
		q.Set("revision", rev)
	}
	if wAfter, ok, err := mcpArgCursor(args, "waivers_after"); err != nil {
		return err
	} else if ok && wAfter != "" {
		q.Set("waivers_after", wAfter)
	}
	if wLimit, ok, err := mcpArgInt64(args, "waivers_limit", false); err != nil {
		return err
	} else if ok {
		if wLimit < 1 {
			return errors.New("waivers_limit must be positive")
		}
		q.Set("waivers_limit", strconv.FormatInt(wLimit, 10))
	}
	return nil
}

func buildMCPQuery(toolName string, args map[string]json.RawMessage) (url.Values, error) {
	q := url.Values{}
	if toolName == "artel_plan" || toolName == "artel_card_results" {
		if v, ok, err := mcpArgInt64(args, "version", false); err != nil {
			return nil, err
		} else if ok {
			if v < 1 {
				return nil, errors.New("version must be positive")
			}
			q.Set("version", strconv.FormatInt(v, 10))
		}
		if toolName == "artel_plan" {
			return q, nil
		}
	}
	if toolName == "artel_checks" {
		if err := appendMCPChecksQuery(q, args); err != nil {
			return nil, err
		}
	}
	if after, ok, err := mcpArgCursor(args, "after"); err != nil {
		return nil, err
	} else if ok && after != "" {
		q.Set("after", after)
	}
	if limit, ok, err := mcpArgInt64(args, "limit", false); err != nil {
		return nil, err
	} else if ok {
		if limit < 1 {
			return nil, errors.New("limit must be positive")
		}
		q.Set("limit", strconv.FormatInt(limit, 10))
	}
	return q, nil
}

func buildMCPPostBody(toolName string, args map[string]json.RawMessage) (map[string]any, error) {
	switch toolName {
	case "artel_start":
		return map[string]any{}, nil
	case "artel_move":
		return buildMCPMoveBody(args)
	case "artel_submit_candidate":
		return buildMCPSubmitCandidateBody(args)
	case "artel_message":
		return buildMCPMessageBody(args)
	case "artel_add_card":
		return buildMCPAddCardBody(args)
	case "artel_approve_card":
		return buildMCPApproveCardBody(args)
	case "artel_save_plan":
		return buildMCPSavePlanBody(args)
	case "artel_ask", "artel_ask_owner":
		return buildMCPAskBody(args)
	case "artel_request_review":
		return buildMCPRequestReviewBody(args)
	case "artel_run_checks":
		return buildMCPRunChecksBody(args)
	case "artel_run_tech_op":
		return buildMCPRunTechOpBody(args)
	case "artel_retry_tech_op":
		return map[string]any{}, nil
	case "artel_close":
		return buildMCPCloseBody(args)
	default:
		return nil, errors.New("unsupported mutation tool")
	}
}

func buildMCPMoveBody(args map[string]json.RawMessage) (map[string]any, error) {
	state, _, err := mcpArgString(args, "state", true)
	if err != nil {
		return nil, err
	}
	ver, _, err := mcpArgInt64(args, "expected_version", true)
	if err != nil || ver < 1 {
		return nil, errors.New("positive expected_version required")
	}
	body := map[string]any{"state": state, "expected_version": ver}
	if reason, ok, err := mcpArgString(args, "reason", false); err != nil {
		return nil, err
	} else if ok {
		body["reason"] = reason
	}
	if rev, ok, err := mcpArgString(args, "revision", false); err != nil {
		return nil, err
	} else if ok {
		body["revision"] = rev
	}
	if ra, ok, err := mcpArgString(args, "review_action", false); err != nil {
		return nil, err
	} else if ok {
		if !domain.CardReviewAction(ra) {
			return nil, errors.New("invalid review_action (expected accept, rework or resubmit)")
		}
		body["review_action"] = ra
	}
	if ev, ok, err := mcpArgString(args, "evidence", false); err != nil {
		return nil, err
	} else if ok {
		body["evidence"] = ev
	}
	if ac, ok, err := mcpArgString(args, "artifact_content", false); err != nil {
		return nil, err
	} else if ok {
		body["artifact_content"] = ac
	}
	if mt, ok, err := mcpArgString(args, "artifact_media_type", false); err != nil {
		return nil, err
	} else if ok {
		body["artifact_media_type"] = mt
	}
	if link, ok, err := parseMCPMoveCauseLink(args); err != nil {
		return nil, err
	} else if ok {
		body["cause_link"] = link
	}
	return body, nil
}

func parseMCPMoveCauseLink(args map[string]json.RawMessage) (*domain.CardReworkCauseLink, bool, error) {
	raw, ok := args["cause_link"]
	if !ok {
		return nil, false, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, false, errors.New("cause_link must not be null")
	}
	var link domain.CardReworkCauseLink
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&link); err != nil || dec.Decode(new(any)) != io.EOF {
		return nil, false, errors.New("cause_link must be a valid cause link object")
	}
	if err := link.Validate(); err != nil {
		return nil, false, err
	}
	return &link, true, nil
}

func buildMCPSubmitCandidateBody(args map[string]json.RawMessage) (map[string]any, error) {
	ver, _, err := mcpArgInt64(args, "expected_version", true)
	if err != nil || ver < 1 {
		return nil, errors.New("positive expected_version required")
	}
	summary, _, err := mcpArgString(args, "summary", true)
	if err != nil || strings.TrimSpace(summary) == "" {
		return nil, errors.New("non-empty summary required")
	}
	return map[string]any{"expected_version": ver, "summary": summary}, nil
}

func buildMCPMessageBody(args map[string]json.RawMessage) (map[string]any, error) {
	recipient, _, err := mcpArgString(args, "recipient", true)
	if err != nil {
		return nil, err
	}
	text, _, err := mcpArgString(args, "text", true)
	if err != nil {
		return nil, err
	}
	return map[string]any{"recipient": recipient, "text": text}, nil
}

func buildMCPAddCardBody(args map[string]json.RawMessage) (map[string]any, error) {
	title, _, err := mcpArgString(args, "title", true)
	if err != nil {
		return nil, err
	}
	body := map[string]any{"title": title}
	if deps, ok, err := mcpArgStringSlice(args, "depends_on", false); err != nil {
		return nil, err
	} else if ok {
		body["depends_on"] = deps
	}
	if cons, ok, err := mcpArgBool(args, "consultation"); err != nil {
		return nil, err
	} else if ok {
		body["consultation"] = cons
	}
	if rawSpec, ok := args["spec"]; ok {
		if bytes.Equal(bytes.TrimSpace(rawSpec), []byte("null")) {
			return nil, errors.New("spec must not be null")
		}
		var spec domain.TaskSpec
		dec := json.NewDecoder(bytes.NewReader(rawSpec))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&spec); err != nil {
			return nil, errors.New("spec must be a valid task spec object")
		}
		body["spec"] = &spec
	}
	return body, nil
}

func buildMCPApproveCardBody(args map[string]json.RawMessage) (map[string]any, error) {
	ver, _, err := mcpArgInt64(args, "expected_version", true)
	if err != nil || ver < 1 {
		return nil, errors.New("positive expected_version required")
	}
	reason, _, err := mcpArgString(args, "reason", true)
	if err != nil {
		return nil, err
	}
	body := map[string]any{"expected_version": ver, "reason": reason}
	if title, ok, err := mcpArgString(args, "title", false); err != nil {
		return nil, err
	} else if ok {
		body["title"] = title
	}
	deps, hasDeps, err := mcpArgStringSlice(args, "depends_on", false)
	if err != nil {
		return nil, err
	}
	clearDeps, hasClear, err := mcpArgBool(args, "clear_depends_on")
	if err != nil {
		return nil, err
	}
	if hasClear && hasDeps {
		return nil, errors.New("cannot combine clear_depends_on with depends_on")
	}
	if hasDeps {
		body["depends_on"] = deps
	} else if clearDeps {
		body["depends_on"] = []string{}
	}
	return body, nil
}

func buildMCPSavePlanBody(args map[string]json.RawMessage) (map[string]any, error) {
	ver, _, err := mcpArgInt64(args, "expected_version", true)
	if err != nil || ver < 0 {
		return nil, errors.New("non-negative expected_version required")
	}
	text, _, err := mcpArgString(args, "text", true)
	if err != nil {
		return nil, err
	}
	cardIDs, _, err := mcpArgStringSlice(args, "card_ids", true)
	if err != nil {
		return nil, err
	}
	return map[string]any{"expected_version": ver, "text": text, "card_ids": cardIDs}, nil
}

func buildMCPAskBody(args map[string]json.RawMessage) (map[string]any, error) {
	question, _, err := mcpArgString(args, "question", true)
	if err != nil {
		return nil, err
	}
	scope, _, err := mcpArgString(args, "scope", true)
	if err != nil {
		return nil, err
	}
	options, _, err := mcpArgStringSlice(args, "options", true)
	if err != nil {
		return nil, err
	}
	rec, _, err := mcpArgString(args, "recommendation", true)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"question":       question,
		"scope":          scope,
		"options":        options,
		"recommendation": rec,
	}
	if reviewID, ok, err := mcpArgString(args, "review_id", false); err != nil {
		return nil, err
	} else if ok {
		body["review_id"] = reviewID
	}
	return body, nil
}

func buildMCPRequestReviewBody(args map[string]json.RawMessage) (map[string]any, error) {
	rev, _, err := mcpArgString(args, "revision", true)
	if err != nil {
		return nil, err
	}
	verif, _, err := mcpArgString(args, "verification", true)
	if err != nil {
		return nil, err
	}
	body := map[string]any{"revision": rev, "verification": verif}
	if cv, ok, err := mcpArgStringSlice(args, "card_versions", false); err != nil {
		return nil, err
	} else if ok {
		body["card_versions"] = cv
	}
	if retryOf, ok, err := mcpArgString(args, "retry_of", false); err != nil {
		return nil, err
	} else if ok {
		body["retry_of"] = retryOf
	}
	if scope, ok, err := mcpArgString(args, "review_scope", false); err != nil {
		return nil, err
	} else if ok {
		if scope != "request" && scope != "chain" && scope != "task" && scope != "integration" {
			return nil, errors.New("review_scope must be request, chain, task, or integration")
		}
		body["review_scope"] = scope
	}
	return body, nil
}

func buildMCPRunChecksBody(args map[string]json.RawMessage) (map[string]any, error) {
	_, hasCard, err := mcpArgString(args, "card", false)
	if err != nil {
		return nil, err
	}
	rev, hasRev, err := mcpArgString(args, "revision", !hasCard)
	if err != nil {
		return nil, err
	}
	body := map[string]any{}
	if hasRev {
		body["revision"] = rev
	}
	if cv, ok, err := mcpArgStringSlice(args, "card_versions", false); err != nil {
		return nil, err
	} else if ok {
		if hasCard {
			return nil, errors.New("card_versions is only supported for request-level checks; omit it when card is provided")
		}
		body["card_versions"] = cv
	}
	if erv, ok, err := mcpArgInt64(args, "expected_result_version", false); err != nil {
		return nil, err
	} else if ok {
		if !hasCard {
			return nil, errors.New("expected_result_version is only supported when card is provided")
		}
		if erv < 1 {
			return nil, errors.New("expected_result_version must be positive")
		}
		body["expected_result_version"] = erv
	}
	return body, nil
}

func buildMCPRunTechOpBody(args map[string]json.RawMessage) (map[string]any, error) {
	card, _, err := mcpArgString(args, "card", true)
	if err != nil || !validCanonicalID(card) {
		return nil, errors.New("valid card UUID required")
	}
	ver, _, err := mcpArgInt64(args, "expected_version", true)
	if err != nil || ver < 1 {
		return nil, errors.New("positive expected_version required")
	}
	rev, _, err := mcpArgString(args, "revision", true)
	if err != nil {
		return nil, err
	}
	kind, _, err := mcpArgString(args, "kind", true)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"card_id":          card,
		"expected_version": ver,
		"revision":         rev,
		"kind":             kind,
	}
	if profile, ok, err := mcpArgString(args, "profile", false); err != nil {
		return nil, err
	} else if ok {
		if kind != string(domain.TechOpKindCandidateCheck) {
			return nil, errors.New("profile is only supported for candidate_check")
		}
		if profile == "" {
			return nil, errors.New("profile must be non-empty when provided")
		}
		body["profile"] = profile
	}
	return body, nil
}

func buildMCPCloseBody(args map[string]json.RawMessage) (map[string]any, error) {
	verif, _, err := mcpArgString(args, "verification", true)
	if err != nil {
		return nil, err
	}
	summary, _, err := mcpArgString(args, "summary", true)
	if err != nil {
		return nil, err
	}
	body := map[string]any{"verification": verif, "summary": summary}
	if rev, ok, err := mcpArgString(args, "revision", false); err != nil {
		return nil, err
	} else if ok && rev != "" {
		body["revision"] = rev
	}
	if cv, ok, err := mcpArgStringSlice(args, "card_versions", false); err != nil {
		return nil, err
	} else if ok {
		body["card_versions"] = cv
	}
	return body, nil
}

func executeMCPToolHTTP(client resultOwnerClient, spec mcpToolSpec, expectedRequestID, path, key string, body any) mcpToolCallResult {
	reqClient := client
	if spec.LongTimeout && client.client != nil {
		cloned := *client.client
		cloned.Timeout = app.WorkspaceTimeout + 10*time.Second
		reqClient.client = &cloned
	}
	resp, err := reqClient.do(spec.Method, path, key, body)
	if err != nil {
		return mcpAmbiguousOrTransportError(spec.Method, key, "arteld request failed or timed out before confirmation", "arteld request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, mcpMaxResponseBytes+1))
	if readErr != nil || len(data) > mcpMaxResponseBytes {
		return mcpAmbiguousOrTransportError(spec.Method, key, "arteld response was interrupted or exceeded size limit", "failed to read arteld response")
	}
	return decodeMCPHTTPResult(spec, expectedRequestID, key, resp.StatusCode, data)
}

func mcpAmbiguousOrTransportError(method, key, postDetail, getMsg string) mcpToolCallResult {
	if method == http.MethodPost && key != "" {
		return mcpOutcomeUnknownResult(key, postDetail)
	}
	return mcpToolErrorResult("transport_error", getMsg)
}

func decodeMCPHTTPResult(spec mcpToolSpec, expectedRequestID, key string, statusCode int, data []byte) mcpToolCallResult {
	if statusCode >= 500 && statusCode <= 599 && spec.Method == http.MethodPost && key != "" {
		return mcpOutcomeUnknownResult(key, fmt.Sprintf("arteld returned HTTP %d", statusCode))
	}
	validSuccess := statusCode == http.StatusOK ||
		(spec.Method == http.MethodPost && statusCode == http.StatusCreated) ||
		((spec.Name == "artel_submit_candidate" || spec.Name == "artel_run_tech_op" || spec.Name == "artel_retry_tech_op") && statusCode == http.StatusAccepted)
	if validSuccess {
		if !validMCPSuccessReceipt(spec, expectedRequestID, data) {
			if spec.Method == http.MethodPost && key != "" {
				return mcpOutcomeUnknownResult(key, "arteld returned an unreadable mutation receipt")
			}
			return mcpToolErrorResult("invalid_response", "arteld returned invalid JSON response")
		}
		return mcpToolCallResult{Content: []mcpContentBlock{{Type: "text", Text: string(data)}}}
	}
	var domErr domain.Error
	if json.Unmarshal(data, &domErr) == nil && domErr.Code != "" && domErr.Message != "" {
		if encoded, err := json.Marshal(domErr); err == nil {
			return mcpToolCallResult{
				Content: []mcpContentBlock{{Type: "text", Text: string(encoded)}},
				IsError: true,
			}
		}
	}
	return mcpToolErrorResult("api_error", fmt.Sprintf("API rejected operation (HTTP %d)", statusCode))
}

func validMCPSubmitCandidateReceipt(expectedRequestID string, trimmed []byte) bool {
	var intent struct {
		ID        string `json:"id"`
		RequestID string `json:"request_id"`
		Status    string `json:"status"`
	}
	return json.Unmarshal(trimmed, &intent) == nil && intent.ID != "" && intent.RequestID == expectedRequestID && intent.Status != ""
}

func validMCPSuccessReceipt(spec mcpToolSpec, expectedRequestID string, data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return false
	}
	if spec.Method != http.MethodPost {
		return true
	}
	if spec.Name == "artel_submit_candidate" {
		return validMCPSubmitCandidateReceipt(expectedRequestID, trimmed)
	}
	if spec.Name == "artel_save_plan" {
		var receipt struct {
			RequestID string `json:"request_id"`
			Version   int64  `json:"version"`
		}
		return json.Unmarshal(trimmed, &receipt) == nil && receipt.RequestID == expectedRequestID && receipt.Version >= 1
	}
	if spec.Name == "artel_run_checks" {
		var runs []struct {
			ID        string `json:"id"`
			RequestID string `json:"request_id"`
		}
		if json.Unmarshal(trimmed, &runs) != nil || len(runs) == 0 {
			return false
		}
		for _, r := range runs {
			if !validCanonicalID(r.ID) || r.RequestID != expectedRequestID {
				return false
			}
		}
		return true
	}
	if spec.Name == "artel_start" || spec.Name == "artel_close" {
		var receipt struct {
			ID string `json:"id"`
		}
		return json.Unmarshal(trimmed, &receipt) == nil && receipt.ID == expectedRequestID
	}
	var receipt struct {
		ID        string `json:"id"`
		RequestID string `json:"request_id"`
	}
	return json.Unmarshal(trimmed, &receipt) == nil && validCanonicalID(receipt.ID) && receipt.RequestID == expectedRequestID
}

func mcpOutcomeUnknownResult(key, detail string) mcpToolCallResult {
	payload, _ := json.Marshal(struct {
		Code           string `json:"code"`
		Message        string `json:"message"`
		IdempotencyKey string `json:"idempotency_key"`
	}{
		Code:           "outcome_unknown",
		Message:        fmt.Sprintf("%s; mutation outcome unknown; inspect recorded state or retry the exact same payload with idempotency_key=%s", detail, key),
		IdempotencyKey: key,
	})
	return mcpToolCallResult{
		Content: []mcpContentBlock{{Type: "text", Text: string(payload)}},
		IsError: true,
	}
}

func mcpToolErrorResult(code, message string) mcpToolCallResult {
	payload, _ := json.Marshal(struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{Code: code, Message: message})
	return mcpToolCallResult{
		Content: []mcpContentBlock{{Type: "text", Text: string(payload)}},
		IsError: true,
	}
}

func mcpSchema(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	s := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func mcpAllowed(keys ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		m[k] = struct{}{}
	}
	return m
}

func mcpStrProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func mcpIntProp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func mcpBoolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func mcpStrArrayProp(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}

var mcpToolCatalog = []mcpToolSpec{
	{
		Name:        "artel_show",
		Description: "Read the current Artel request summary, state, protocol version, and review_required flag.",
		Method:      http.MethodGet,
		PathSuffix:  "",
		Schema:      mcpSchema(nil),
		AllowedArgs: mcpAllowed(),
	},
	{
		Name:        "artel_cards",
		Description: "List cards on the current Artel request (paginated via after/limit).",
		Method:      http.MethodGet,
		PathSuffix:  "/cards",
		Schema: mcpSchema(map[string]any{
			"after": mcpIntProp("Integer pagination cursor from next_after"),
			"limit": mcpIntProp("Maximum items to return"),
		}),
		AllowedArgs: mcpAllowed("after", "limit"),
	},
	{
		Name:        "artel_card",
		Description: "Read one card by UUID (state, version, review_status, dependencies_ready, unsatisfied_dependencies).",
		Method:      http.MethodGet,
		PathSuffix:  "/cards/{card}",
		Schema:      mcpSchema(map[string]any{"card": mcpStrProp("Canonical card UUID")}, "card"),
		AllowedArgs: mcpAllowed("card"),
	},
	{
		Name:        "artel_card_results",
		Description: "List immutable versioned deliverable results recorded for one task card (or direct upstream dependency card). Supports after/limit pagination and exact version lookup.",
		Method:      http.MethodGet,
		PathSuffix:  "/cards/{card}/results",
		Schema: mcpSchema(map[string]any{
			"card":    mcpStrProp("Canonical card UUID"),
			"after":   mcpIntProp("Optional result_version pagination cursor from next_after"),
			"limit":   mcpIntProp("Optional maximum results per page (1..50)"),
			"version": mcpIntProp("Optional exact positive result_version to fetch"),
		}, "card"),
		AllowedArgs: mcpAllowed("card", "after", "limit", "version"),
	},
	{
		Name:        "artel_transitions",
		Description: "List transition history for one card (paginated via after/limit).",
		Method:      http.MethodGet,
		PathSuffix:  "/cards/{card}/transitions",
		Schema: mcpSchema(map[string]any{
			"card":  mcpStrProp("Canonical card UUID"),
			"after": mcpIntProp("Integer pagination cursor from next_after"),
			"limit": mcpIntProp("Maximum items to return"),
		}, "card"),
		AllowedArgs: mcpAllowed("card", "after", "limit"),
	},
	{
		Name:        "artel_move",
		Description: "Transition a card stage or review status (e.g. planned->development, development->review with revision, or review_action accept/rework/resubmit).",
		Method:      http.MethodPost,
		PathSuffix:  "/cards/{card}/transition",
		LongTimeout: true,
		Schema: mcpSchema(map[string]any{
			"card":                mcpStrProp("Canonical card UUID"),
			"state":               mcpStrProp("Target card stage (planned, development, review, testing, pull_request, release, done)"),
			"expected_version":    mcpIntProp("Current card version for optimistic concurrency"),
			"reason":              mcpStrProp("Optional transition or review reason"),
			"revision":            mcpStrProp("Full local git commit SHA when submitting or resubmitting to review"),
			"review_action":       mcpStrProp("Optional review_flow_v1 action: accept, rework, or resubmit"),
			"evidence":            mcpStrProp("Verification evidence recorded on immutable task_result_v1 CardResult (required when submitting deliverable_kind=artifact cards; optional for git cards)"),
			"artifact_content":    mcpStrProp("UTF-8 deliverable content for deliverable_kind=artifact task_result_v1 cards (max 192 KiB)"),
			"artifact_media_type": mcpStrProp("Optional media type for artifact_content (defaults to text/markdown)"),
			"cause_link": map[string]any{
				"type":                 "object",
				"description":          "Optional coordinator-only prior-evidence link on task_result_v1 rework binding this rework to a specific gating finding in the card's latest verified failed review round.",
				"additionalProperties": false,
				"required":             []string{"prior_review_id", "prior_finding_id", "criterion", "mechanism"},
				"properties": map[string]any{
					"prior_review_id":  mcpStrProp("Canonical UUID of the card's latest verified failed review round"),
					"prior_finding_id": mcpStrProp("Unique gating finding ID from prior_review_id"),
					"criterion":        mcpStrProp("Concrete violated acceptance criterion identifier"),
					"mechanism":        mcpStrProp("Concrete violated rule or processing mechanism"),
					"effect":           mcpStrProp("Optional concrete observable invariant violation"),
				},
			},
			"idempotency_key": mcpStrProp("Optional canonical UUID idempotency key for safe retries"),
		}, "card", "state", "expected_version"),
		AllowedArgs: mcpAllowed("card", "state", "expected_version", "reason", "revision", "review_action", "evidence", "artifact_content", "artifact_media_type", "cause_link", "idempotency_key"),
	},
	{
		Name:        "artel_submit_candidate",
		Description: "Explicitly submit modified worktree files as a candidate revision for arteld to commit atomically after this turn finishes (returns HTTP 202 immediately).",
		Method:      http.MethodPost,
		PathSuffix:  "/cards/{card}/submit-candidate",
		Schema: mcpSchema(map[string]any{
			"card":             mcpStrProp("Canonical card UUID"),
			"expected_version": mcpIntProp("Current card version for optimistic concurrency"),
			"summary":          mcpStrProp("Concise commit summary describing the submitted candidate changes"),
			"idempotency_key":  mcpStrProp("Optional canonical UUID idempotency key for safe retries"),
		}, "card", "expected_version", "summary"),
		AllowedArgs: mcpAllowed("card", "expected_version", "summary", "idempotency_key"),
	},
	{
		Name:        "artel_channel",
		Description: "Read request channel messages (paginated via after/limit).",
		Method:      http.MethodGet,
		PathSuffix:  "/channel",
		Schema: mcpSchema(map[string]any{
			"after": mcpIntProp("Integer pagination cursor from next_after"),
			"limit": mcpIntProp("Maximum items to return"),
		}),
		AllowedArgs: mcpAllowed("after", "limit"),
	},
	{
		Name:        "artel_message",
		Description: "Send an addressed message in the request channel to coordinator, owner, or a card UUID.",
		Method:      http.MethodPost,
		PathSuffix:  "/channel",
		Schema: mcpSchema(map[string]any{
			"recipient":       mcpStrProp("Recipient address: coordinator, owner, or canonical card UUID"),
			"text":            mcpStrProp("Message body"),
			"idempotency_key": mcpStrProp("Optional canonical UUID idempotency key for safe retries"),
		}, "recipient", "text"),
		AllowedArgs: mcpAllowed("recipient", "text", "idempotency_key"),
	},
	{
		Name:        "artel_decisions",
		Description: "List recorded owner decisions on the current request (paginated via after/limit).",
		Method:      http.MethodGet,
		PathSuffix:  "/decisions",
		Schema: mcpSchema(map[string]any{
			"after": mcpIntProp("Integer pagination cursor from next_after"),
			"limit": mcpIntProp("Maximum items to return"),
		}),
		AllowedArgs: mcpAllowed("after", "limit"),
	},
	{
		Name:        "artel_plan",
		Description: "Read the latest shared request plan or a specific plan version.",
		Method:      http.MethodGet,
		PathSuffix:  "/plan",
		Schema:      mcpSchema(map[string]any{"version": mcpIntProp("Optional positive plan version number")}),
		AllowedArgs: mcpAllowed("version"),
	},
	{
		Name:            "artel_start",
		Description:     "Coordinator only: start a todo request and initialize its isolated workspace.",
		Method:          http.MethodPost,
		PathSuffix:      "/start",
		CoordinatorOnly: true,
		LongTimeout:     true,
		Schema:          mcpSchema(map[string]any{"idempotency_key": mcpStrProp("Optional canonical UUID idempotency key")}),
		AllowedArgs:     mcpAllowed("idempotency_key"),
	},
	{
		Name:            "artel_add_card",
		Description:     "Coordinator only: create a planned card with optional dependencies, consultation hold, and task_result_v1 deliverable spec.",
		Method:          http.MethodPost,
		PathSuffix:      "/cards",
		CoordinatorOnly: true,
		Schema: mcpSchema(map[string]any{
			"title":        mcpStrProp("Card title"),
			"depends_on":   mcpStrArrayProp("Optional list of prerequisite card UUIDs"),
			"consultation": mcpBoolProp("Hold card in consultation=pending before development"),
			"spec": map[string]any{
				"type":        "object",
				"description": "Required under task_result_v1 (optional in legacy protocols): executable deliverable contract with required expected_result, acceptance_criteria, and verification_method, plus optional subject, deliverable_kind (git|artifact), delivery_target (local|mr), manual_fallback, and exclusions.",
				"properties": map[string]any{
					"subject":             mcpStrProp("Optional subject/scope summary"),
					"expected_result":     mcpStrProp("Required under task_result_v1: concrete independently acceptable outcome"),
					"deliverable_kind":    mcpStrProp("Optional: git (default on git projects) or artifact (default on workspace_mode=none projects)"),
					"delivery_target":     mcpStrProp("Optional: local (default) or mr (git tasks only)"),
					"acceptance_criteria": mcpStrProp("Required under task_result_v1: non-empty acceptance criteria description string"),
					"verification_method": mcpStrProp("Required under task_result_v1: how the result is verified before acceptance"),
					"manual_fallback":     mcpStrProp("Optional: explicitly permitted clean-failure manual continuation path (only before partial state writes)"),
					"exclusions":          mcpStrProp("Optional: explicit scope exclusions that are out of scope for this task"),
				},
			},
			"idempotency_key": mcpStrProp("Optional canonical UUID idempotency key"),
		}, "title"),
		AllowedArgs: mcpAllowed("title", "depends_on", "consultation", "spec", "idempotency_key"),
	},
	{
		Name:            "artel_approve_card",
		Description:     "Coordinator only: approve a consultation=pending planned card for development.",
		Method:          http.MethodPost,
		PathSuffix:      "/cards/{card}/approve",
		CoordinatorOnly: true,
		Schema: mcpSchema(map[string]any{
			"card":             mcpStrProp("Canonical card UUID"),
			"expected_version": mcpIntProp("Current card version"),
			"reason":           mcpStrProp("Approval rationale"),
			"title":            mcpStrProp("Optional updated card title"),
			"depends_on":       mcpStrArrayProp("Optional replacement prerequisite card UUIDs"),
			"clear_depends_on": mcpBoolProp("Clear card dependencies (mutually exclusive with depends_on)"),
			"idempotency_key":  mcpStrProp("Optional canonical UUID idempotency key"),
		}, "card", "expected_version", "reason"),
		AllowedArgs: mcpAllowed("card", "expected_version", "reason", "title", "depends_on", "clear_depends_on", "idempotency_key"),
	},
	{
		Name:            "artel_save_plan",
		Description:     "Coordinator only: save a new immutable version of the shared request plan.",
		Method:          http.MethodPost,
		PathSuffix:      "/plan",
		CoordinatorOnly: true,
		Schema: mcpSchema(map[string]any{
			"expected_version": mcpIntProp("Current plan version (0 for initial plan)"),
			"text":             mcpStrProp("Plan text"),
			"card_ids":         mcpStrArrayProp("Canonical card UUIDs covered by this plan"),
			"idempotency_key":  mcpStrProp("Optional canonical UUID idempotency key"),
		}, "expected_version", "text", "card_ids"),
		AllowedArgs: mcpAllowed("expected_version", "text", "card_ids", "idempotency_key"),
	},
	{
		Name:            "artel_ask",
		Description:     "Coordinator only: ask the owner a genuine product/policy decision with options and recommendation.",
		Method:          http.MethodPost,
		PathSuffix:      "/decisions",
		CoordinatorOnly: true,
		Schema: mcpSchema(map[string]any{
			"question":        mcpStrProp("Decision question for the owner"),
			"scope":           mcpStrProp("Decision scope"),
			"options":         mcpStrArrayProp("Concise option labels"),
			"recommendation":  mcpStrProp("Recommended option"),
			"review_id":       mcpStrProp("Optional canonical review UUID binding a review-continuation decision to the latest exhausted review"),
			"idempotency_key": mcpStrProp("Optional canonical UUID idempotency key"),
		}, "question", "scope", "options", "recommendation"),
		AllowedArgs: mcpAllowed("question", "scope", "options", "recommendation", "review_id", "idempotency_key"),
	},
	{
		Name:                "artel_ask_owner",
		Description:         "Direct-mode developer only: ask the owner a genuine product/policy decision with options and recommendation.",
		Method:              http.MethodPost,
		PathSuffix:          "/decisions",
		DirectDeveloperOnly: true,
		Schema: mcpSchema(map[string]any{
			"question":        mcpStrProp("Decision question for the owner"),
			"scope":           mcpStrProp("Decision scope"),
			"options":         mcpStrArrayProp("Concise option labels"),
			"recommendation":  mcpStrProp("Recommended option"),
			"idempotency_key": mcpStrProp("Optional canonical UUID idempotency key"),
		}, "question", "scope", "options", "recommendation"),
		AllowedArgs: mcpAllowed("question", "scope", "options", "recommendation", "idempotency_key"),
	},
	{
		Name:            "artel_reviews",
		Description:     "Coordinator only: list external revmux review rounds on the current request (or on one card when card is provided in task_result_v1).",
		Method:          http.MethodGet,
		PathSuffix:      "/reviews",
		CoordinatorOnly: true,
		Schema: mcpSchema(map[string]any{
			"card":  mcpStrProp("Optional canonical card UUID for per-task reviews in task_result_v1"),
			"after": mcpIntProp("Integer pagination cursor from next_after"),
			"limit": mcpIntProp("Maximum items to return"),
		}),
		AllowedArgs: mcpAllowed("card", "after", "limit"),
	},
	{
		Name:            "artel_review",
		Description:     "Coordinator only: inspect one external revmux review round by UUID (pass card for per-task reviews in task_result_v1).",
		Method:          http.MethodGet,
		PathSuffix:      "/reviews/{review}",
		CoordinatorOnly: true,
		Schema: mcpSchema(map[string]any{
			"card":   mcpStrProp("Optional canonical card UUID for per-task review in task_result_v1"),
			"review": mcpStrProp("Canonical review UUID"),
		}, "review"),
		AllowedArgs: mcpAllowed("card", "review"),
	},
	{
		Name:            "artel_request_review",
		Description:     "Coordinator only: request an external revmux review round for the verified local revision (pass card for per-task review in task_result_v1).",
		Method:          http.MethodPost,
		PathSuffix:      "/reviews",
		CoordinatorOnly: true,
		LongTimeout:     true,
		Schema: mcpSchema(map[string]any{
			"card":            mcpStrProp("Optional canonical card UUID for per-task review in task_result_v1"),
			"revision":        mcpStrProp("Full verified local commit SHA"),
			"verification":    mcpStrProp("Verification summary for the revision"),
			"card_versions":   mcpStrArrayProp("Optional integrated card versions as CARD_UUID@VERSION"),
			"retry_of":        mcpStrProp("Optional prior degraded review UUID when retrying"),
			"review_scope":    mcpStrProp("Optional diff scope: task/chain (for card reviews) or request/chain/integration (for request reviews)"),
			"idempotency_key": mcpStrProp("Optional canonical UUID idempotency key"),
		}, "revision", "verification"),
		AllowedArgs: mcpAllowed("card", "revision", "verification", "card_versions", "retry_of", "review_scope", "idempotency_key"),
	},
	{
		Name:        "artel_checks",
		Description: "Inspect required acceptance check criteria, latest run statuses, and waivers for the current request or one card (pass card for per-task checks in task_result_v1; waivers_after/waivers_limit are request-level only).",
		Method:      http.MethodGet,
		PathSuffix:  "/checks",
		Schema: mcpSchema(map[string]any{
			"card":          mcpStrProp("Optional canonical card UUID for per-task checks in task_result_v1"),
			"revision":      mcpStrProp("Optional exact commit SHA to inspect check outcomes against (Git requests/cards only)"),
			"after":         mcpIntProp("Optional integer pagination cursor from runs_next_after"),
			"limit":         mcpIntProp("Optional maximum runs to return"),
			"waivers_after": mcpIntProp("Optional integer pagination cursor from waivers_next_after (request-level only)"),
			"waivers_limit": mcpIntProp("Optional maximum waivers to return (request-level only)"),
		}),
		AllowedArgs: mcpAllowed("card", "revision", "after", "limit", "waivers_after", "waivers_limit"),
	},
	{
		Name:            "artel_run_checks",
		Description:     "Coordinator only: queue trusted isolated acceptance checks for the verified local revision (pass card for per-task checks in task_result_v1; omit revision for deliverable_kind=artifact cards; omit card_versions when card is set).",
		Method:          http.MethodPost,
		PathSuffix:      "/checks/run",
		CoordinatorOnly: true,
		LongTimeout:     true,
		Schema: mcpSchema(map[string]any{
			"card":                    mcpStrProp("Optional canonical card UUID for per-task checks in task_result_v1"),
			"revision":                mcpStrProp("Full verified local commit SHA (required for request-level and Git card checks; omit for artifact cards)"),
			"expected_result_version": mcpIntProp("Optional positive CardResult version CAS pin when card is provided"),
			"card_versions":           mcpStrArrayProp("Request-level only (omit when card is provided): every card as CARD_UUID@VERSION for multi-card requests"),
			"idempotency_key":         mcpStrProp("Optional canonical UUID idempotency key"),
		}),
		AllowedArgs: mcpAllowed("card", "revision", "expected_result_version", "card_versions", "idempotency_key"),
	},
	{
		Name:            "artel_tech_ops",
		Description:     "Coordinator only: list iterative technical operations (candidate_check, candidate_review) on the current request.",
		Method:          http.MethodGet,
		PathSuffix:      "/tech-ops",
		CoordinatorOnly: true,
		Schema:          mcpSchema(nil),
		AllowedArgs:     mcpAllowed(),
	},
	{
		Name:            "artel_run_tech_op",
		Description:     "Coordinator only: queue an iterative technical operation (candidate_check or candidate_review) for a verified card revision.",
		Method:          http.MethodPost,
		PathSuffix:      "/tech-ops",
		CoordinatorOnly: true,
		LongTimeout:     true,
		Schema: mcpSchema(map[string]any{
			"card":             mcpStrProp("Canonical card UUID"),
			"expected_version": mcpIntProp("Current card version for optimistic concurrency"),
			"revision":         mcpStrProp("Full verified local commit SHA"),
			"kind":             mcpStrProp("Technical operation kind: candidate_check or candidate_review"),
			"profile":          mcpStrProp("Optional named delivery_checks profile (only supported for candidate_check)"),
			"idempotency_key":  mcpStrProp("Optional canonical UUID idempotency key"),
		}, "card", "expected_version", "revision", "kind"),
		AllowedArgs: mcpAllowed("card", "expected_version", "revision", "kind", "profile", "idempotency_key"),
	},
	{
		Name:            "artel_retry_tech_op",
		Description:     "Coordinator only: retry a failed, unavailable, or interrupted technical operation on the same card revision.",
		Method:          http.MethodPost,
		PathSuffix:      "/tech-ops/{op}/retry",
		CoordinatorOnly: true,
		LongTimeout:     true,
		Schema: mcpSchema(map[string]any{
			"op":              mcpStrProp("Canonical technical operation UUID to retry"),
			"idempotency_key": mcpStrProp("Optional canonical UUID idempotency key"),
		}, "op"),
		AllowedArgs: mcpAllowed("op", "idempotency_key"),
	},
	{
		Name:            "artel_close",
		Description:     "Coordinator only: close the request with the verified local revision, verification, summary, and card versions.",
		Method:          http.MethodPost,
		PathSuffix:      "/close",
		CoordinatorOnly: true,
		LongTimeout:     true,
		Schema: mcpSchema(map[string]any{
			"revision":        mcpStrProp("Full verified local commit SHA (required for legacy/review_flow_v1; optional for multi-branch or artifact task_result_v1)"),
			"verification":    mcpStrProp("Verification summary"),
			"summary":         mcpStrProp("Concise final summary in the owner's language"),
			"card_versions":   mcpStrArrayProp("Optional integrated card versions as CARD_UUID@VERSION"),
			"idempotency_key": mcpStrProp("Optional canonical UUID idempotency key"),
		}, "verification", "summary"),
		AllowedArgs: mcpAllowed("revision", "verification", "summary", "card_versions", "idempotency_key"),
	},
}

func runMCP(args []string, out, errOut io.Writer) int {
	return mcpCmd(args, os.Stdin, out, errOut)
}
