package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

// All adapter output (including stderr, updates and remote error messages) is
// untrusted and may contain private content. Return only local diagnostics.
var (
	errWire               = errors.New("invalid or interrupted ACP exchange")
	errMissingModelOption = errors.New("ACP configOptions omitted model selection option")
)

type transportClosedError struct{}

func (transportClosedError) Error() string { return errWire.Error() }
func (transportClosedError) Unwrap() error { return errWire }

var errTransportClosed error = transportClosedError{}

type observedMCPToolCall struct {
	server       string
	tool         string
	active       bool
	correlatable bool
	poisoned     bool
}

type observedPromptTool struct {
	failed bool
}

const (
	maxObservedPromptTools     = 1024
	maxObservedGuardianDenials = 256
)

type rpc struct {
	in                       *json.Encoder
	out                      *bufio.Scanner
	sequence                 int
	method                   string
	sessionID                string
	loadFallback             bool
	mcpServerName            string
	mcpAllowedTools          map[string]struct{}
	observedMCPCalls         map[string]observedMCPToolCall
	observedMCPCallsOverflow bool
	mcpCorrelationDisabled   bool
	observedPromptTools      map[string]observedPromptTool
	observedGuardianDenials  map[string]string
	obs                      TurnObservation
	captureOutput            bool
	maxOutputBytes           int
	outputBuf                bytes.Buffer
	rawFrame                 []byte
	research                 *researchExchange
	activity                 *promptActivity
	handoff                  *handoffRecoveryObserver
}
type frame struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    *int            `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}
type object = map[string]any

type rpcError struct {
	method string
	code   *int
}

func (e rpcError) Error() string {
	if e.code == nil {
		return fmt.Sprintf("%s refused (ACP code unknown)", e.method)
	}
	return fmt.Sprintf("%s refused (ACP code %d)", e.method, *e.code)
}

func (c *rpc) call(method string, params object, result any) error {
	c.method = method
	defer func() { c.method = "" }()
	c.handoff.observeRequest(method, params)
	c.sequence++
	if err := c.in.Encode(object{"jsonrpc": "2.0", "id": c.sequence, "method": method, "params": params}); err != nil {
		c.handoff.fail()
		return errTransportClosed
	}
	for {
		f, err := c.readFrame()
		if err != nil {
			c.handoff.fail()
			return err
		}
		if f.Method != "" {
			var approvedOptID string
			var permissionApproved bool
			if len(f.ID) > 0 && f.Method == "session/request_permission" {
				approvedOptID, permissionApproved = c.allowScopedArtelMCPPermissionFrame(c.rawFrame)
			}
			c.handoff.observeFrameWithPermission(method, f, c.rawFrame, permissionApproved)
			if err := c.incoming(f, approvedOptID, permissionApproved); err != nil {
				c.handoff.fail()
				return err
			}
			continue
		}
		if string(f.ID) != strconv.Itoa(c.sequence) {
			c.handoff.fail()
			return errWire
		}
		c.handoff.observeFrame(method, f, c.rawFrame)
		if f.Error != nil {
			c.handoff.fail()
			c.obs.FailureStage = SafeRPCStage(method)
			if f.Error.Code != nil {
				code := *f.Error.Code
				c.obs.RPCCode = &code
			} else {
				c.obs.RPCCode = nil
			}
			c.obs.RPCErrorCategory = classifyRPCErrorCategory(f.Error.Message, f.Error.Data)
			return rpcError{method: method, code: c.obs.RPCCode}
		}
		if len(f.Result) == 0 || json.Unmarshal(f.Result, result) != nil {
			c.handoff.fail()
			return errWire
		}
		return nil
	}
}

func (c *rpc) readFrame() (frame, error) {
	if c.research != nil {
		raw, ok := <-c.research.frames
		if !ok {
			return frame{}, c.research.readError
		}
		c.rawFrame = raw
		return decodeResearchFrame(raw)
	} else {
		if !c.out.Scan() {
			return frame{}, scannerError(c.out)
		}
		c.rawFrame = c.out.Bytes()
	}
	return decodeRPCFrame(c.rawFrame)
}

func decodeRPCFrame(raw []byte) (frame, error) {
	var f frame
	if json.Unmarshal(raw, &f) != nil || f.Version != "2.0" {
		return frame{}, errWire
	}
	return f, nil
}

func scannerError(out *bufio.Scanner) error {
	if out.Err() == nil {
		return errTransportClosed
	}
	return errWire
}

func (c *rpc) handleIncomingNotification(f frame) error {
	if f.Method != "session/update" {
		return nil
	}
	if cost := parseUsageUpdateCost(f.Params, c.sessionID); cost != nil {
		switch c.method {
		case "session/load":
			c.obs.PrePromptSessionCost = cost
		case "session/prompt":
			c.obs.SessionCost = cost
		}
	}
	if c.activity != nil && c.method == "session/prompt" {
		c.activity.observe(c.rawFrame, f.Params, c.sessionID)
	}
	if c.method == "session/prompt" {
		c.observePromptUpdate(c.rawFrame)
	}
	if c.captureOutput && c.method == "session/prompt" {
		chunk, ok, chunkErr := parseAgentMessageChunk(f.Params, c.sessionID)
		if chunkErr != nil {
			return chunkErr
		}
		if ok {
			if c.maxOutputBytes > 0 && c.outputBuf.Len()+len(chunk) > c.maxOutputBytes {
				return ErrOutputTooLarge
			}
			c.outputBuf.WriteString(chunk)
		}
	}
	return nil
}

func (c *rpc) validatePromptIncomingEnvelope(f frame) {
	if c.method != "session/prompt" || c.research != nil {
		return
	}
	fields, strict := handoffStrictFields(c.rawFrame, frameCanonicalKeys)
	if !strict {
		c.poisonActiveMCPCorrelations()
		return
	}
	switch f.Method {
	case "session/update":
		if _, ok := strictUpdateEnvelopeParams(c.rawFrame); !ok {
			c.poisonActiveMCPCorrelations()
		}
	case "session/request_permission":
		if _, ok := strictPermissionEnvelopeParams(c.rawFrame); !ok {
			c.poisonActiveMCPCorrelations()
		}
	default:
		if fields["id"] != nil && !isValidJSONRPCScalarID(fields["id"]) {
			c.poisonActiveMCPCorrelations()
		}
	}
}

func (c *rpc) incoming(f frame, approvedOptID string, permissionApproved bool) error {
	if c.research != nil {
		if err := c.research.checkUpdate(f, c.sessionID); err != nil {
			return err
		}
	}
	c.validatePromptIncomingEnvelope(f)
	if len(f.ID) == 0 {
		return c.handleIncomingNotification(f)
	}
	reply := object{"jsonrpc": "2.0", "id": f.ID}
	if f.Method == "session/request_permission" {
		if permissionApproved {
			c.obs.PermissionApprovals++
			reply["result"] = object{"outcome": object{"outcome": "selected", "optionId": approvedOptID}}
		} else {
			c.recordCancelledPermission(c.rawFrame)
			reply["result"] = object{"outcome": object{"outcome": "cancelled"}}
		}
	} else {
		reply["error"] = object{"code": -32601, "message": "Unsupported client method"}
	}
	if c.in.Encode(reply) != nil {
		return errTransportClosed
	}
	return nil
}

// decodeStrictUniqueJSONObject decodes one JSON object in O(n) time, rejecting
// duplicate or Unicode simple-fold colliding keys via foldKey.
func decodeStrictUniqueJSONObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, false
	}
	out := make(map[string]json.RawMessage)
	seen := make(map[string]struct{})
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := kTok.(string)
		if !ok {
			return nil, false
		}
		folded := foldKey(key)
		if _, dup := seen[folded]; dup {
			return nil, false
		}
		seen[folded] = struct{}{}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, false
		}
		out[key] = val
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return out, true
}

func decodeExactJSONString(fields map[string]json.RawMessage, exactKey string) (string, bool) {
	raw, exists := fields[exactKey]
	if !exists {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil || s == "" {
		return "", false
	}
	return s, true
}

func hasFoldedKeyOtherThan(fields map[string]json.RawMessage, exactKey string) bool {
	for k := range fields {
		if k != exactKey && strings.EqualFold(k, exactKey) {
			return true
		}
	}
	return false
}

func extractStrictSingleAliasString(fields map[string]json.RawMessage, accepted ...string) (string, bool) {
	var found string
	matched := 0
	for k, raw := range fields {
		isCandidate := false
		isAcceptedExact := false
		for _, alias := range accepted {
			if k == alias {
				isCandidate = true
				isAcceptedExact = true
				break
			}
			if strings.EqualFold(k, alias) {
				isCandidate = true
			}
		}
		if !isCandidate {
			continue
		}
		if !isAcceptedExact {
			return "", false
		}
		var s string
		if json.Unmarshal(raw, &s) != nil || s == "" {
			return "", false
		}
		matched++
		found = s
	}
	if matched != 1 {
		return "", false
	}
	return found, true
}

func extractStrictMCPPermissionTarget(raw json.RawMessage) (server, tool string, ok bool) {
	fields, valid := decodeStrictUniqueJSONObject(raw)
	if !valid {
		return "", "", false
	}
	server, sOK := extractStrictSingleAliasString(fields, "ServerName", "serverName", "server_name", "server")
	tool, tOK := extractStrictSingleAliasString(fields, "ToolName", "toolName", "tool_name", "tool")
	return server, tool, sOK && tOK
}

func selectUnambiguousAllowOnceOption(rawOptions json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(rawOptions)
	if len(trimmed) < 2 || trimmed[0] != '[' {
		return "", false
	}
	var rawElems []json.RawMessage
	if json.Unmarshal(trimmed, &rawElems) != nil || len(rawElems) == 0 {
		return "", false
	}
	seenIDs := make(map[string]struct{}, len(rawElems))
	var chosen string
	for _, elem := range rawElems {
		optFields, ok := decodeStrictUniqueJSONObject(elem)
		if !ok || hasFoldedKeyOtherThan(optFields, "optionId") || hasFoldedKeyOtherThan(optFields, "kind") {
			return "", false
		}
		optID, idOK := decodeExactJSONString(optFields, "optionId")
		kind, kindOK := decodeExactJSONString(optFields, "kind")
		if !idOK || !kindOK {
			return "", false
		}
		if _, dup := seenIDs[optID]; dup {
			return "", false
		}
		seenIDs[optID] = struct{}{}
		if kind == "allow_once" && chosen == "" {
			chosen = optID
		}
	}
	return chosen, chosen != ""
}

func isValidJSONRPCScalarID(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	switch trimmed[0] {
	case '"':
		var s string
		return json.Unmarshal(trimmed, &s) == nil
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		var n json.Number
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&n); err != nil {
			return false
		}
		_, err := dec.Token()
		return errors.Is(err, io.EOF)
	default:
		return false
	}
}

func strictPermissionEnvelopeParams(rawFrame []byte) (json.RawMessage, bool) {
	fields, ok := handoffStrictFields(rawFrame, frameCanonicalKeys)
	if !ok || fields["result"] != nil || fields["error"] != nil || fields["params"] == nil || !isValidJSONRPCScalarID(fields["id"]) {
		return nil, false
	}
	var ver, method string
	if json.Unmarshal(fields["jsonrpc"], &ver) != nil || ver != "2.0" {
		return nil, false
	}
	if json.Unmarshal(fields["method"], &method) != nil || method != "session/request_permission" {
		return nil, false
	}
	return fields["params"], true
}

// allowScopedArtelMCPPermissionFrame validates the full raw JSON-RPC envelope
// (including scalar JSON-RPC id and strict unique keys) before delegating to
// allowScopedArtelMCPPermission so duplicate/ambiguous envelopes can never
// approve a request.
func (c *rpc) allowScopedArtelMCPPermissionFrame(rawFrame []byte) (string, bool) {
	rawParams, ok := strictPermissionEnvelopeParams(rawFrame)
	if !ok {
		return "", false
	}
	return c.allowScopedArtelMCPPermission(rawParams)
}

func extractScopedArtelMCPToolCall(rawToolCall json.RawMessage) (server, tool, toolCallID string, ok bool) {
	tcFields, valid := decodeStrictUniqueJSONObject(rawToolCall)
	if !valid || hasAnyFoldedKey(tcFields, "name", "rawInput", "args", "toolCallId", "approved", "status") || !optionalApprovedTrue(tcFields) {
		return "", "", "", false
	}
	if _, hasStatus := tcFields["status"]; hasStatus {
		status, statusOK := decodeExactJSONString(tcFields, "status")
		if !statusOK || (status != "pending" && status != "in_progress") {
			return "", "", "", false
		}
	}
	tcName, nameOK := decodeExactJSONString(tcFields, "name")
	if !nameOK || tcName != "call_mcp_tool" {
		return "", "", "", false
	}
	if _, hasID := tcFields["toolCallId"]; hasID {
		id, idOK := decodeExactJSONString(tcFields, "toolCallId")
		if !idOK || len(id) > maxHandoffRecoveryCallIDBytes {
			return "", "", "", false
		}
		toolCallID = id
	}
	server, tool, ok = extractStrictMCPPermissionTarget(tcFields["rawInput"])
	if !ok {
		return "", "", "", false
	}
	if rawArgs, hasArgs := tcFields["args"]; hasArgs {
		argServer, argTool, argOK := extractStrictMCPPermissionTarget(rawArgs)
		if !argOK || argServer != server || argTool != tool {
			return "", "", "", false
		}
	}
	return server, tool, toolCallID, true
}

func (c *rpc) canApproveArtelMCP() bool {
	return c.research == nil && c.method == "session/prompt" && c.obs.MCPAttached &&
		c.mcpServerName != "" && len(c.mcpAllowedTools) > 0 && c.sessionID != ""
}

// allowScopedArtelMCPPermission returns (optionID, true) ONLY when every strict
// boundary holds:
//   - never in research mode;
//   - only during session/prompt on the active sessionID (never during connect
//     or session/load history replay);
//   - only when Artel explicitly attached its scoped stdio MCP server for this turn;
//   - strict Unicode simple-fold key uniqueness across envelope, params, toolCall,
//     rawInput, args, and options, with exact key lookups (no case-insensitive
//     struct folding);
//   - params must not carry an explicit approved=false or non-boolean approved flag;
//   - only for either:
//     (a) direct MCP dispatch (toolCall.name == "call_mcp_tool") with unambiguous
//     rawInput (and matching optional args) targeting this turn's MCP server
//     and a tool in this participant's exact allowlist, OR
//     (b) a Codex-style correlated toolCallId previously registered by a strict,
//     unambiguous live session/prompt tool_call update targeting this turn's
//     MCP server and an allowlisted tool, consumed single-use on approval;
//   - only via an unambiguous single-use "allow_once" option with unique optionId
//     (never "allow_always" or duplicate optionIds).
func (c *rpc) checkAndConsumeTrackedMCPCall(id, server, tool string, consume bool) bool {
	if id == "" {
		return true
	}
	if len(id) > maxHandoffRecoveryCallIDBytes || c.mcpCorrelationDisabled || c.observedMCPCallsOverflow {
		return false
	}
	if entry, found := c.observedMCPCalls[id]; found {
		if entry.poisoned || !entry.active || entry.server != server || entry.tool != tool {
			return false
		}
		if consume {
			entry.active = false
			entry.correlatable = false
			c.observedMCPCalls[id] = entry
		}
		return true
	}
	if consume {
		if c.observedMCPCalls == nil {
			c.observedMCPCalls = make(map[string]observedMCPToolCall)
		}
		if len(c.observedMCPCalls) >= maxObservedPromptTools {
			c.observedMCPCallsOverflow = true
			return false
		}
		c.observedMCPCalls[id] = observedMCPToolCall{server: server, tool: tool, active: false}
	}
	return true
}

func (c *rpc) allowScopedArtelMCPPermission(raw json.RawMessage) (string, bool) {
	if !c.canApproveArtelMCP() {
		return "", false
	}
	top, ok := decodeStrictUniqueJSONObject(raw)
	if !ok || hasAnyFoldedKey(top, "sessionId", "toolCall", "options", "approved") || !optionalApprovedTrue(top) {
		return "", false
	}
	sessID, sessOK := decodeExactJSONString(top, "sessionId")
	if !sessOK || sessID != c.sessionID {
		return "", false
	}
	server, tool, callID, ok := extractScopedArtelMCPToolCall(top["toolCall"])
	if !ok {
		server, tool, callID, ok = c.extractCorrelatedArtelMCPToolCall(top["toolCall"])
	}
	if !ok || server != c.mcpServerName {
		return "", false
	}
	if _, allowed := c.mcpAllowedTools[tool]; !allowed {
		return "", false
	}
	if !c.checkAndConsumeTrackedMCPCall(callID, server, tool, false) {
		return "", false
	}
	optID, selected := selectUnambiguousAllowOnceOption(top["options"])
	if !selected || !c.checkAndConsumeTrackedMCPCall(callID, server, tool, true) {
		return "", false
	}
	return optID, true
}

func hasAnyFoldedKey(obj map[string]json.RawMessage, keys ...string) bool {
	for _, k := range keys {
		if hasFoldedKeyOtherThan(obj, k) {
			return true
		}
	}
	return false
}

func optionalApprovedTrue(top map[string]json.RawMessage) bool {
	rawApproved, hasApproved := top["approved"]
	if !hasApproved {
		return true
	}
	var approved bool
	return json.Unmarshal(rawApproved, &approved) == nil && approved
}

func validCorrelatedToolCallFields(tcFields map[string]json.RawMessage) (string, bool) {
	if hasAnyFoldedKey(tcFields, "toolCallId", "kind", "status") {
		return "", false
	}
	for k := range tcFields {
		switch k {
		case "toolCallId", "kind", "status", "title", "locations", "content", "_meta":
		default:
			return "", false
		}
	}
	id, idOK := decodeExactJSONString(tcFields, "toolCallId")
	if !idOK || len(id) > maxHandoffRecoveryCallIDBytes {
		return "", false
	}
	if _, hasKind := tcFields["kind"]; hasKind {
		if kind, ok := decodeExactJSONString(tcFields, "kind"); !ok || kind != "execute" {
			return "", false
		}
	}
	if _, hasStatus := tcFields["status"]; hasStatus {
		if status, ok := decodeExactJSONString(tcFields, "status"); !ok || (status != "pending" && status != "in_progress") {
			return "", false
		}
	}
	return id, true
}

func (c *rpc) extractCorrelatedArtelMCPToolCall(rawToolCall json.RawMessage) (server, tool, id string, ok bool) {
	if len(c.observedMCPCalls) == 0 {
		return "", "", "", false
	}
	tcFields, valid := decodeStrictUniqueJSONObject(rawToolCall)
	if !valid {
		return "", "", "", false
	}
	id, ok = validCorrelatedToolCallFields(tcFields)
	if !ok {
		return "", "", "", false
	}
	entry, found := c.observedMCPCalls[id]
	if !found || entry.poisoned || !entry.active || !entry.correlatable || entry.server == "" || entry.tool == "" {
		return "", "", "", false
	}
	return entry.server, entry.tool, id, true
}

func extractStrictCodexMCPStartInput(raw json.RawMessage) (server, tool string, ok bool) {
	fields, valid := decodeStrictUniqueJSONObject(raw)
	if !valid {
		return "", "", false
	}
	for k := range fields {
		switch k {
		case "server", "tool", "arguments":
		default:
			return "", "", false
		}
	}
	server, sOK := decodeExactJSONString(fields, "server")
	tool, tOK := decodeExactJSONString(fields, "tool")
	return server, tool, sOK && tOK
}

func extractGuardianReviewStatus(rawOutput json.RawMessage) string {
	if len(bytes.TrimSpace(rawOutput)) == 0 {
		return ""
	}
	outFields, ok := decodeStrictUniqueJSONObject(rawOutput)
	if !ok {
		return ""
	}
	reviewFields, ok := decodeStrictUniqueJSONObject(outFields["review"])
	if !ok {
		return ""
	}
	status, ok := decodeExactJSONString(reviewFields, "status")
	if !ok {
		return ""
	}
	return status
}

func (c *rpc) recordGuardianDenial(toolCallID, reviewStatus, toolStatus string) {
	kind := ""
	switch reviewStatus {
	case "timedOut":
		kind = "timedOut"
	case "denied", "aborted":
		kind = "denied"
	default:
		if toolStatus == "failed" {
			kind = "denied"
		}
	}
	if kind == "" {
		return
	}
	c.handoff.observeDenied()
	if c.observedGuardianDenials == nil {
		c.observedGuardianDenials = make(map[string]string)
	}
	prev, seen := c.observedGuardianDenials[toolCallID]
	if !seen {
		if len(c.observedGuardianDenials) >= maxObservedGuardianDenials {
			return
		}
		c.observedGuardianDenials[toolCallID] = kind
		c.obs.AdapterPermissionDenials++
		if kind == "timedOut" {
			c.obs.AdapterPermissionTimeouts++
		}
		return
	}
	if prev != "timedOut" && kind == "timedOut" {
		c.observedGuardianDenials[toolCallID] = kind
		c.obs.AdapterPermissionTimeouts++
	}
}

func strictUpdateEnvelopeParams(rawFrame []byte) (json.RawMessage, bool) {
	fields, ok := handoffStrictFields(rawFrame, frameCanonicalKeys)
	if !ok || fields["id"] != nil || fields["result"] != nil || fields["error"] != nil || fields["params"] == nil {
		return nil, false
	}
	var ver, method string
	if json.Unmarshal(fields["jsonrpc"], &ver) != nil || ver != "2.0" {
		return nil, false
	}
	if json.Unmarshal(fields["method"], &method) != nil || method != "session/update" {
		return nil, false
	}
	return fields["params"], true
}

func (c *rpc) poisonActiveMCPCorrelations() {
	c.mcpCorrelationDisabled = true
	for id, entry := range c.observedMCPCalls {
		entry.active = false
		entry.correlatable = false
		entry.poisoned = true
		c.observedMCPCalls[id] = entry
	}
}

func validCorrelatedMCPUpdateKeys(update map[string]json.RawMessage) bool {
	if hasAnyFoldedKey(update, "sessionUpdate", "toolCallId", "kind", "status", "rawInput", "title", "name", "args", "command", "server", "tool", "approved") {
		return false
	}
	for k := range update {
		switch k {
		case "sessionUpdate", "toolCallId", "kind", "status", "title", "rawInput", "rawOutput", "content", "locations", "_meta":
		default:
			return false
		}
	}
	return true
}

func validDirectMCPUpdateKeys(update map[string]json.RawMessage) bool {
	if hasAnyFoldedKey(update, "sessionUpdate", "toolCallId", "kind", "status", "rawInput", "title", "name", "args", "command", "server", "tool", "approved") {
		return false
	}
	if !optionalApprovedTrue(update) {
		return false
	}
	for _, forbidden := range []string{"command", "server", "tool"} {
		if _, exists := update[forbidden]; exists {
			return false
		}
	}
	if _, hasName := update["name"]; hasName {
		name, ok := decodeExactJSONString(update, "name")
		if !ok || name != "call_mcp_tool" {
			return false
		}
	}
	return true
}

func extractStrictDirectMCPUpdateTarget(update map[string]json.RawMessage) (server, tool string, hasInput, ok bool) {
	if !validDirectMCPUpdateKeys(update) {
		return "", "", false, false
	}
	rawIn := bytes.TrimSpace(update["rawInput"])
	hasRawIn := len(rawIn) > 0 && !bytes.Equal(rawIn, []byte("null"))
	rawArgs, hasArgs := update["args"]
	if !hasRawIn && !hasArgs {
		return "", "", false, true
	}
	if hasRawIn {
		s, t, inOK := extractStrictMCPPermissionTarget(rawIn)
		if !inOK {
			return "", "", true, false
		}
		server, tool = s, t
	}
	if hasArgs {
		as, at, argsOK := extractStrictMCPPermissionTarget(rawArgs)
		if !argsOK || (hasRawIn && (as != server || at != tool)) {
			return "", "", true, false
		}
		server, tool = as, at
	}
	return server, tool, true, true
}

func decodeOptionalStrictMCPToolStatus(update map[string]json.RawMessage) (status string, present, valid bool) {
	if _, exists := update["status"]; !exists {
		return "", false, true
	}
	s, ok := decodeExactJSONString(update, "status")
	if !ok || !validHandoffToolStatus(s) {
		return "", true, false
	}
	return s, true, true
}

func decodeOptionalStrictMCPToolKind(update map[string]json.RawMessage) (kind string, present, valid bool) {
	if _, exists := update["kind"]; !exists {
		return "", false, true
	}
	k, ok := decodeExactJSONString(update, "kind")
	if !ok {
		return "", true, false
	}
	return k, true, true
}

func (c *rpc) observePromptMCPToolUpdate(sessionUpdate, toolCallID string, update map[string]json.RawMessage) {
	if c.research != nil || !c.obs.MCPAttached || c.mcpServerName == "" {
		return
	}
	if c.observedMCPCalls == nil {
		c.observedMCPCalls = make(map[string]observedMCPToolCall)
	}
	status, statusPresent, statusValid := decodeOptionalStrictMCPToolStatus(update)
	kind, kindPresent, kindValid := decodeOptionalStrictMCPToolKind(update)
	if sessionUpdate == "tool_call" {
		c.observePromptMCPToolStart(toolCallID, kind, kindPresent, kindValid, status, statusPresent, statusValid, update)
		return
	}
	c.observePromptMCPToolProgress(toolCallID, kind, kindPresent, kindValid, status, statusValid, update)
}

func (c *rpc) observePromptMCPToolStart(toolCallID, kind string, kindPresent, kindValid bool, status string, statusPresent, statusValid bool, update map[string]json.RawMessage) {
	if prev, exists := c.observedMCPCalls[toolCallID]; exists {
		prev.active = false
		prev.correlatable = false
		prev.poisoned = true
		c.observedMCPCalls[toolCallID] = prev
		return
	}
	if len(c.observedMCPCalls) >= maxObservedPromptTools {
		c.observedMCPCallsOverflow = true
		return
	}
	// Reserve every observed tool_call ID immediately as an inactive poisoned
	// tombstone so a non-MCP or invalid start can never be resurrected by a
	// conflicting duplicate start with the same ID.
	c.observedMCPCalls[toolCallID] = observedMCPToolCall{poisoned: true}
	if c.mcpCorrelationDisabled || c.observedMCPCallsOverflow || !kindValid || !statusValid {
		return
	}
	active := !statusPresent || status == "pending" || status == "in_progress"
	if kindPresent && kind == "execute" && validCorrelatedMCPUpdateKeys(update) {
		if server, tool, ok := extractStrictCodexMCPStartInput(update["rawInput"]); ok && server == c.mcpServerName {
			c.observedMCPCalls[toolCallID] = observedMCPToolCall{
				server:       server,
				tool:         tool,
				active:       active,
				correlatable: true,
			}
			return
		}
	}
	if server, tool, hasIn, ok := extractStrictDirectMCPUpdateTarget(update); ok && hasIn && server == c.mcpServerName {
		c.observedMCPCalls[toolCallID] = observedMCPToolCall{
			server:       server,
			tool:         tool,
			active:       active,
			correlatable: false,
		}
	}
}

func matchesCodexProgressUpdate(entry observedMCPToolCall, kind string, kindPresent bool, update map[string]json.RawMessage) bool {
	if !validCorrelatedMCPUpdateKeys(update) || (kindPresent && kind != "execute") {
		return false
	}
	trimmed := bytes.TrimSpace(update["rawInput"])
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return true
	}
	server, tool, ok := extractStrictCodexMCPStartInput(trimmed)
	return ok && server == entry.server && tool == entry.tool
}

func (c *rpc) observePromptMCPToolProgress(toolCallID, kind string, kindPresent, kindValid bool, status string, statusValid bool, update map[string]json.RawMessage) {
	entry, exists := c.observedMCPCalls[toolCallID]
	if !exists {
		if len(c.observedMCPCalls) >= maxObservedPromptTools {
			c.observedMCPCallsOverflow = true
			return
		}
		// Reserve a poisoned tombstone for any out-of-order update on an unseen ID
		// so a delayed tool_call start can never activate it.
		c.observedMCPCalls[toolCallID] = observedMCPToolCall{poisoned: true}
		return
	}
	if !kindValid || !statusValid {
		entry.active = false
		entry.correlatable = false
		entry.poisoned = true
	} else if !matchesCodexProgressUpdate(entry, kind, kindPresent, update) {
		server, tool, hasIn, ok := extractStrictDirectMCPUpdateTarget(update)
		if ok && (!hasIn || (server == entry.server && tool == entry.tool)) {
			entry.correlatable = false
		} else {
			entry.active = false
			entry.correlatable = false
			entry.poisoned = true
		}
	}
	if status == "completed" || status == "failed" {
		entry.active = false
		entry.correlatable = false
	}
	c.observedMCPCalls[toolCallID] = entry
}

func (c *rpc) observeGuardianUpdate(toolCallID, status string, update map[string]json.RawMessage) {
	c.poisonTrackedMCPCallID(toolCallID)
	revStatus := extractGuardianReviewStatus(update["rawOutput"])
	if revStatus == "" {
		revStatus = extractGuardianReviewStatus(update["rawInput"])
	}
	c.recordGuardianDenial(toolCallID, revStatus, status)
}

func (c *rpc) poisonOnExplicitUpdateDenial(update map[string]json.RawMessage) {
	if optionalApprovedTrue(update) {
		return
	}
	if id, ok := decodeExactJSONString(update, "toolCallId"); ok && len(id) <= maxHandoffRecoveryCallIDBytes {
		c.poisonTrackedMCPCallID(id)
		return
	}
	c.poisonActiveMCPCorrelations()
}

func (c *rpc) observePromptUpdate(rawFrame []byte) {
	if c.sessionID == "" {
		return
	}
	rawParams, strictEnv := strictUpdateEnvelopeParams(rawFrame)
	if !strictEnv {
		c.poisonActiveMCPCorrelations()
		return
	}
	top, ok := decodeStrictUniqueJSONObject(rawParams)
	if !ok || hasAnyFoldedKey(top, "sessionId", "update") {
		c.poisonActiveMCPCorrelations()
		return
	}
	sessID, sessOK := decodeExactJSONString(top, "sessionId")
	if !sessOK {
		c.poisonActiveMCPCorrelations()
		return
	}
	if sessID != c.sessionID {
		return
	}
	update, ok := decodeStrictUniqueJSONObject(top["update"])
	if !ok || hasAnyFoldedKey(update, "sessionUpdate", "toolCallId", "kind", "status", "rawInput", "approved") {
		c.poisonActiveMCPCorrelations()
		return
	}
	if rawApproved, hasApproved := update["approved"]; hasApproved && handoffLiteralFalse(rawApproved) {
		c.obs.AdapterPermissionDenials++
	}
	c.poisonOnExplicitUpdateDenial(update)
	kind, ok := decodeExactJSONString(update, "sessionUpdate")
	if !ok {
		c.poisonActiveMCPCorrelations()
		return
	}
	if kind != "tool_call" && kind != "tool_call_update" {
		return
	}
	toolCallID, ok := decodeExactJSONString(update, "toolCallId")
	if !ok || len(toolCallID) > maxHandoffRecoveryCallIDBytes {
		c.poisonActiveMCPCorrelations()
		return
	}
	status, _ := decodeExactJSONString(update, "status")
	if strings.HasPrefix(toolCallID, "guardian_assessment:") {
		c.observeGuardianUpdate(toolCallID, status, update)
		return
	}
	c.recordObservedPromptTool(toolCallID, status)
	c.observePromptMCPToolUpdate(kind, toolCallID, update)
}

func (c *rpc) recordObservedPromptTool(toolCallID, status string) {
	if c.observedPromptTools == nil {
		c.observedPromptTools = make(map[string]observedPromptTool)
	}
	st, seen := c.observedPromptTools[toolCallID]
	if !seen {
		if len(c.observedPromptTools) >= maxObservedPromptTools {
			return
		}
		c.obs.ToolCallsObserved++
	}
	if status == "failed" && !st.failed {
		st.failed = true
		c.obs.FailedToolCalls++
	}
	c.observedPromptTools[toolCallID] = st
}

func (c *rpc) poisonTrackedMCPCallID(id string) {
	if id == "" || len(id) > maxHandoffRecoveryCallIDBytes {
		return
	}
	if c.observedMCPCalls == nil {
		c.observedMCPCalls = make(map[string]observedMCPToolCall)
	}
	if entry, found := c.observedMCPCalls[id]; found {
		entry.active = false
		entry.correlatable = false
		entry.poisoned = true
		c.observedMCPCalls[id] = entry
		return
	}
	if len(c.observedMCPCalls) >= maxObservedPromptTools {
		c.observedMCPCallsOverflow = true
		return
	}
	c.observedMCPCalls[id] = observedMCPToolCall{poisoned: true}
}

func (c *rpc) poisonTrackedMCPCallFromCancelledPermission(raw json.RawMessage) {
	top, ok := decodeStrictUniqueJSONObject(raw)
	if !ok || hasAnyFoldedKey(top, "sessionId", "toolCall") {
		c.poisonActiveMCPCorrelations()
		return
	}
	sessID, ok := decodeExactJSONString(top, "sessionId")
	if !ok {
		c.poisonActiveMCPCorrelations()
		return
	}
	if sessID != c.sessionID {
		return
	}
	tcFields, ok := decodeStrictUniqueJSONObject(top["toolCall"])
	if !ok || hasFoldedKeyOtherThan(tcFields, "toolCallId") {
		c.poisonActiveMCPCorrelations()
		return
	}
	if _, hasID := tcFields["toolCallId"]; hasID {
		id, ok := decodeExactJSONString(tcFields, "toolCallId")
		if !ok || len(id) > maxHandoffRecoveryCallIDBytes {
			c.poisonActiveMCPCorrelations()
			return
		}
		c.poisonTrackedMCPCallID(id)
	}
}

func (c *rpc) recordCancelledPermission(rawFrame []byte) {
	c.obs.PermissionDenials++
	c.handoff.observeDenied()
	if c.method != "session/prompt" {
		c.obs.PermissionConnectDenials++
		return
	}
	c.obs.PermissionPromptDenials++
	rawParams, strictEnv := strictPermissionEnvelopeParams(rawFrame)
	if !strictEnv {
		c.poisonActiveMCPCorrelations()
		c.obs.PermissionDeniedNonArtel++
		return
	}
	defer c.poisonTrackedMCPCallFromCancelledPermission(rawParams)
	if top, ok := decodeStrictUniqueJSONObject(rawParams); ok {
		if server, _, _, tOK := extractScopedArtelMCPToolCall(top["toolCall"]); tOK && server == c.mcpServerName && c.mcpServerName != "" {
			c.obs.PermissionDeniedArtelMCP++
			return
		}
		if server, _, _, tOK := c.extractCorrelatedArtelMCPToolCall(top["toolCall"]); tOK && server == c.mcpServerName && c.mcpServerName != "" {
			c.obs.PermissionDeniedArtelMCP++
			return
		}
	}
	c.obs.PermissionDeniedNonArtel++
}

type selectOption struct {
	Value   string          `json:"value"`
	Group   json.RawMessage `json:"group"`
	Options json.RawMessage `json:"options"`
}
type selectValue struct {
	Group   json.RawMessage `json:"group"`
	Value   string          `json:"value"`
	Options []selectOption  `json:"options"`
}
type option struct {
	ID       string        `json:"id"`
	Type     string        `json:"type"`
	Category string        `json:"category"`
	Current  any           `json:"currentValue"`
	Options  []selectValue `json:"options"`
}
type session struct {
	ID                 string   `json:"sessionId"`
	Options            []option `json:"configOptions"`
	missingModelOption bool
}

func (o option) offers(value string) bool {
	for _, v := range o.Options {
		if v.Value == value {
			return true
		}
		for _, child := range v.Options {
			if child.Value == value {
				return true
			}
		}
	}
	return false
}
func (c selectOption) valid() bool {
	return c.Value != "" && len(c.Group) == 0 && len(c.Options) == 0
}

func (v selectValue) groupID() (string, bool) {
	if len(v.Group) == 0 {
		return "", false
	}
	var id string
	if json.Unmarshal(v.Group, &id) != nil || id == "" {
		return "", false
	}
	return id, true
}

func (v selectValue) validFlat() bool {
	return v.Value != "" && len(v.Group) == 0 && v.Options == nil
}

func (v selectValue) validGroup() (string, bool) {
	id, ok := v.groupID()
	if !ok || v.Value != "" || len(v.Options) == 0 {
		return "", false
	}
	for _, child := range v.Options {
		if !child.valid() {
			return "", false
		}
	}
	return id, true
}

func validSelectOptions(opts []selectValue) bool {
	if len(opts) == 0 {
		return false
	}
	if opts[0].validFlat() {
		for _, v := range opts[1:] {
			if !v.validFlat() {
				return false
			}
		}
		return true
	}
	seenGroups := make(map[string]struct{}, len(opts))
	for _, v := range opts {
		id, ok := v.validGroup()
		if !ok {
			return false
		}
		if _, dup := seenGroups[id]; dup {
			return false
		}
		seenGroups[id] = struct{}{}
	}
	return true
}

func (o option) valid() bool {
	if o.ID == "" {
		return false
	}
	switch o.Type {
	case "select":
		cur, ok := o.Current.(string)
		if !ok || cur == "" || !validSelectOptions(o.Options) {
			return false
		}
		return o.offers(cur)
	case "boolean":
		_, ok := o.Current.(bool)
		return ok && o.Options == nil
	default:
		return false
	}
}

func isModelOption(o option) bool {
	return o.Category == "model" || o.ID == "model"
}

func missingModelOptionInValidConfig(opts []option) bool {
	if len(opts) == 0 {
		return false
	}
	seen := make(map[string]struct{}, len(opts))
	for _, opt := range opts {
		if isModelOption(opt) || !opt.valid() {
			return false
		}
		if _, dup := seen[opt.ID]; dup {
			return false
		}
		seen[opt.ID] = struct{}{}
	}
	return true
}

type desiredOption struct {
	id    string
	value string
	label string
}

func safeOptionLabel(id, fallback string) string {
	if safe := SafeLevelToken(id); safe != nil {
		return *safe
	}
	return fallback
}

func resolveModelOptionID(opts []option) (string, error) {
	modelID := ""
	foundCategory := false
	for _, opt := range opts {
		if opt.Category != "model" {
			continue
		}
		if foundCategory {
			return "", errors.New("ambiguous model selection option in ACP configOptions")
		}
		foundCategory = true
		if opt.ID == "" || opt.Type != "select" {
			return "", errors.New("configured model value is unavailable")
		}
		modelID = opt.ID
	}
	if foundCategory {
		return modelID, nil
	}
	return "model", nil
}

func (s session) matches(want desiredOption, selected bool) bool {
	var matched *option
	for i := range s.Options {
		if s.Options[i].ID != want.id {
			continue
		}
		if matched != nil {
			return false
		}
		matched = &s.Options[i]
	}
	if matched == nil || matched.Type != "select" || !validSelectOptions(matched.Options) || !matched.offers(want.value) {
		return false
	}
	return !selected || matched.Current == want.value
}

func buildDesiredOptions(modelID string, p Profile) ([]desiredOption, error) {
	desired := make([]desiredOption, 0, 1+len(p.Options)+1)
	desired = append(desired, desiredOption{
		id:    modelID,
		value: p.Model,
		label: "model",
	})
	seen := map[string]struct{}{modelID: {}}
	if p.Level != nil {
		if p.Level.ID == modelID {
			return nil, errors.New("model and level must be distinct options")
		}
		seen[p.Level.ID] = struct{}{}
		desired = append(desired, desiredOption{
			id:    p.Level.ID,
			value: p.Level.Value,
			label: safeOptionLabel(p.Level.ID, "option"),
		})
	}
	for _, opt := range p.Options {
		if opt.ID == "" || opt.Value == "" {
			return nil, errors.New("configured ACP option requires id and value")
		}
		if opt.ID == modelID {
			return nil, errors.New("model and configured options must be distinct")
		}
		if _, dup := seen[opt.ID]; dup {
			return nil, errors.New("configured ACP options must be distinct")
		}
		seen[opt.ID] = struct{}{}
		desired = append(desired, desiredOption{
			id:    opt.ID,
			value: opt.Value,
			label: safeOptionLabel(opt.ID, "option"),
		})
	}
	return desired, nil
}

func (c *rpc) configure(s session, p Profile) error {
	if s.missingModelOption {
		if !c.loadFallback {
			c.obs.SetupMissingModelOption = true
		}
		return errMissingModelOption
	}
	// ACP exposes a semantic category independently of each adapter's option ID.
	// Older adapters provide only the conventional "model" ID.
	modelID, err := resolveModelOptionID(s.Options)
	if err != nil {
		return err
	}
	if c.research != nil {
		if err := c.research.startModeTracking(s.Options); err != nil {
			return err
		}
		p.Options = slices.Clone(p.Options)
		p.Options = append(p.Options, *c.research.sandbox)
	}
	desired, err := buildDesiredOptions(modelID, p)
	if err != nil {
		return err
	}
	for i, want := range desired {
		if !s.matches(want, false) {
			return fmt.Errorf("configured %s value is unavailable", want.label)
		}
		updated, err := c.setConfigOption(s.ID, want)
		if err != nil {
			return err
		}
		s.Options = updated.Options
		updatedModelID, err := resolveModelOptionID(s.Options)
		if err != nil {
			return err
		}
		if updatedModelID != modelID {
			return errors.New("adapter did not confirm configured model")
		}
		for _, previous := range desired[:i+1] {
			if !s.matches(previous, true) {
				return fmt.Errorf("adapter did not confirm configured %s", previous.label)
			}
		}
	}
	if c.research != nil {
		c.research.desired = desired
		c.research.modelID = modelID
	}
	return nil
}

func (c *rpc) setConfigOption(sessionID string, want desiredOption) (session, error) {
	if c.research != nil && want.id == c.research.mode.id {
		c.research.requestedMode = want.value
	}
	var updated session
	if err := c.call("session/set_config_option", object{"sessionId": sessionID, "configId": want.id, "value": want.value}, &updated); err != nil {
		return session{}, err
	}
	if c.research != nil && (!validStrictSessionFrameJSON(c.rawFrame) || !c.research.confirmModeResponse(updated.Options)) {
		return session{}, ErrResearchPolicyUnconfirmed
	}
	return updated, nil
}

// MCPStdioEnv represents one environment variable entry passed to a stdio MCP
// server launched by an ACP adapter.
type MCPStdioEnv struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// MCPStdioServer describes one standard ACP v1 stdio MCP server passed via
// session/new and session/load mcpServers. Never attached in research mode.
type MCPStdioServer struct {
	Name    string        `json:"name"`
	Command string        `json:"command"`
	Args    []string      `json:"args"`
	Env     []MCPStdioEnv `json:"env"`
}

type Turn struct {
	Profile                                         Profile
	Workspace, Endpoint, Artelctl, CredentialFile   string
	RequestID, Participant, PreviousSession, Prompt string
	// MCPServer attaches a per-turn scoped stdio MCP server in session/new and
	// session/load when MCP transport is selected (never used in research mode).
	MCPServer *MCPStdioServer
	// MCPTargetAdapter optionally scopes MCPServer attachment to a canonical
	// adapter slug (e.g. "agy"). A recognized different adapter always vetoes
	// attachment; when adapter identity is unrecognized (nil), attachment is
	// allowed only if MCPAllowUnknownAdapter is true.
	MCPTargetAdapter       string
	MCPAllowUnknownAdapter bool
	// MCPRequired fails closed before session creation if MCPServer cannot be
	// attached (for example, when the owner explicitly selected artel_transport=mcp),
	// preventing silent fallback to the CLI prompt.
	MCPRequired bool
	// MCPAllowedTools is the exact per-role allowlist of artel_* MCP tool names
	// eligible for scoped allow_once approval during session/prompt when
	// MCPServer is attached. Empty disables scoped approval (fail-closed).
	MCPAllowedTools []string
	// MCPPrompt overrides Prompt when MCPServer is attached to the session.
	MCPPrompt    string
	BeforePrompt func(sessionID string, info SessionInfo) error
	// OnActivity runs on the ACP reader and must return without waiting on I/O.
	OnActivity func(domain.ACPActivity)
	// HandoffSignalComplete declares that a trusted adapter reports every tool
	// operation and every permission denial; only then may a clean stream be clear.
	HandoffSignalComplete bool
	CleanupLock           *os.File
	BlockedPaths          []string
}

func (t Turn) environment() []string {
	return []string{"HOME=" + t.Profile.Home, "PATH=" + RoleLaunchPATH(t.Artelctl),
		"ARTEL_ACP_CLI=" + t.Artelctl, "ARTEL_ACP_ENDPOINT=" + t.Endpoint, "ARTEL_ACP_REQUEST=" + t.RequestID,
		"ARTEL_ACP_PARTICIPANT=" + t.Participant, "ARTEL_REQUEST_CREDENTIAL_FILE=" + t.CredentialFile}
}

func (c *rpc) run(t Turn) (obs TurnObservation, err error) {
	c.handoff = newHandoffRecoveryObserver(t.HandoffSignalComplete)
	defer func() { obs.HandoffClearance = c.handoff.clearance() }()
	var init struct {
		Version      int `json:"protocolVersion"`
		Capabilities struct {
			Load bool `json:"loadSession"`
		} `json:"agentCapabilities"`
		AgentInfo json.RawMessage `json:"agentInfo"`
	}
	if err := c.call("initialize", object{"protocolVersion": 1, "clientCapabilities": object{}, "clientInfo": object{"name": "arteld", "version": "1"}}, &init); err != nil {
		c.obs.FailureKind = FailureInit
		c.obs.setupTransportClosed = errors.Is(err, errTransportClosed)
		return c.obs, err
	}
	if init.Version != 1 {
		c.obs.FailureKind = FailureInit
		return c.obs, errors.New("adapter did not negotiate ACP v1")
	}
	// The next scan reuses the buffer. Keep the initialize response only
	// through setup so normal turns need no extra JSON validation.
	initFrame := bytes.Clone(c.rawFrame)
	c.obs.Adapter, c.obs.AdapterVersion = parseAgentInfo(init.AgentInfo)
	s, reused, err := c.session(t, init.Capabilities.Load)
	if err != nil {
		if c.obs.FailureKind == "" {
			c.obs.FailureKind = FailureSession
		}
		c.obs.setupTransportClosed = errors.Is(err, errTransportClosed)
		var refused rpcError
		if c.research != nil && errors.As(err, &refused) {
			return c.obs, ErrResearchSessionRefused
		}
		return c.obs, err
	}
	// A retry discards a saved session. Require unambiguous responses
	// throughout negotiation, whether the adapter loaded or created it.
	s.missingModelOption = missingModelOptionInValidConfig(s.Options) &&
		validStrictSessionFrameJSON(c.rawFrame) && validStrictFrameJSON(initFrame, jsonCtxInitFrame)
	c.obs.SessionReused = reused
	if c.research != nil && !validStrictSessionFrameJSON(c.rawFrame) {
		c.obs.FailureKind = FailureConfig
		return c.obs, ErrResearchPolicyUnconfirmed
	}
	if err = c.configure(s, t.Profile); err != nil {
		c.obs.FailureKind = FailureConfig
		c.obs.setupTransportClosed = errors.Is(err, errTransportClosed)
		if c.research != nil {
			return c.obs, errors.Join(ErrResearchPolicyUnconfirmed, err)
		}
		return c.obs, err
	}
	if err := c.beforePrompt(t, s.ID); err != nil {
		c.obs.setupTransportClosed = false
		return c.obs, err
	}
	if c.research == nil && t.BeforePrompt != nil && t.OnActivity != nil {
		c.activity = &promptActivity{emit: t.OnActivity, calls: make(map[string]domain.ACPActivity)}
		defer func() { c.activity = nil }()
	}
	promptText := t.Prompt
	if c.obs.MCPAttached && t.MCPPrompt != "" {
		promptText = t.MCPPrompt
	}
	return c.prompt(promptText, s.ID)
}

func (c *rpc) beforePrompt(t Turn, sessionID string) error {
	if c.research != nil {
		return c.waitResearchGate(t.BeforePrompt, sessionID)
	}
	if t.BeforePrompt != nil {
		return t.BeforePrompt(sessionID, c.obs.SessionInfo)
	}
	return nil
}

func (c *rpc) prompt(text, sessionID string) (TurnObservation, error) {
	c.obs.setupTransportClosed = false
	c.obs.PromptStarted = true
	var response struct {
		Stop  string          `json:"stopReason"`
		Usage json.RawMessage `json:"usage"`
		Cost  json.RawMessage `json:"cost"`
	}
	err := c.call("session/prompt", object{"sessionId": sessionID, "prompt": []object{{"type": "text", "text": text}}}, &response)
	if err != nil {
		var rErr rpcError
		if errors.As(err, &rErr) {
			c.obs.FailureKind = FailureRPCError
		} else {
			c.obs.FailureKind = FailureWireError
		}
		return c.obs, err
	}
	c.obs.PromptFinished = true
	if handoffResultApprovedFalse(c.rawFrame) {
		c.obs.AdapterPermissionDenials++
	}
	c.obs.StopReason = SafeStopReason(response.Stop)
	c.obs.Usage, c.obs.ExplicitTurnCost = parsePromptUsage(response.Usage, response.Cost)
	if response.Stop != "end_turn" {
		c.obs.FailureKind = FailureNonEndTurn
		return c.obs, errors.New("ACP turn interrupted")
	}
	return c.obs, nil
}
func (c *rpc) shouldAttachMCP(t Turn) bool {
	if c.research != nil || t.MCPServer == nil || t.MCPServer.Name == "" || t.MCPServer.Command == "" {
		return false
	}
	if t.MCPTargetAdapter == "" {
		return true
	}
	if c.obs.Adapter != nil {
		return *c.obs.Adapter == t.MCPTargetAdapter
	}
	return t.MCPAllowUnknownAdapter
}

func (c *rpc) session(t Turn, load bool) (session, bool, error) {
	mcpServers := []object{}
	attachMCP := c.shouldAttachMCP(t)
	if t.MCPRequired && !attachMCP {
		c.obs.FailureKind = FailureConfig
		return session{}, false, errors.New("required Artel MCP transport could not be attached")
	}
	if attachMCP {
		c.mcpServerName = t.MCPServer.Name
		if len(t.MCPAllowedTools) > 0 {
			c.mcpAllowedTools = make(map[string]struct{}, len(t.MCPAllowedTools))
			for _, name := range t.MCPAllowedTools {
				if name != "" {
					c.mcpAllowedTools[name] = struct{}{}
				}
			}
		}
		args := t.MCPServer.Args
		if args == nil {
			args = []string{}
		}
		env := t.MCPServer.Env
		if env == nil {
			env = []MCPStdioEnv{}
		}
		mcpServers = append(mcpServers, object{
			"name":    t.MCPServer.Name,
			"command": t.MCPServer.Command,
			"args":    args,
			"env":     env,
		})
	}
	params := object{"cwd": t.Workspace, "mcpServers": mcpServers}
	var s session
	if load && t.PreviousSession != "" {
		params["sessionId"] = t.PreviousSession
		c.sessionID = t.PreviousSession
		err := c.call("session/load", params, &s)
		if err == nil && len(s.Options) > 0 {
			s.ID = t.PreviousSession
			c.obs.MCPAttached = attachMCP
			return s, true, nil
		}
		if errors.Is(err, errTransportClosed) {
			return s, false, err
		}
		c.loadFallback = true
		c.obs.LoadFallback = true
		c.obs.FailureStage = ""
		c.obs.RPCCode = nil
		c.obs.RPCErrorCategory = ""
		c.sessionID = ""
		c.obs.PrePromptSessionCost = nil
		if attachMCP {
			clearTurnMCPStatusFile(t.MCPServer)
		}
		delete(params, "sessionId")
		s = session{}
	}
	if err := c.call("session/new", params, &s); err != nil {
		return s, false, err
	}
	if s.ID == "" || len(s.ID) > 1024 {
		return s, false, errors.New("adapter returned invalid session")
	}
	c.sessionID = s.ID
	c.obs.MCPAttached = attachMCP
	return s, false, nil
}

// clearTurnMCPStatusFile removes any MCP bridge status written by a failed
// session/load attempt so finishTurnObservation reflects only the active
// replacement session/new bridge.
func clearTurnMCPStatusFile(srv *MCPStdioServer) {
	if srv == nil {
		return
	}
	for i := 0; i+1 < len(srv.Args); i++ {
		if srv.Args[i] == "--status-file" && srv.Args[i+1] != "" {
			_ = os.Remove(srv.Args[i+1])
		}
	}
}

// Run executes one bounded turn. A new process lets waiting assignments
// release their compute slot. Adapters supporting loadSession can reattach
// to their prior session. Other adapters get the same durable Artel context.
func Run(ctx context.Context, t Turn) (TurnObservation, error) {
	if _, ok := ctx.Deadline(); !ok {
		return TurnObservation{FailureKind: FailurePreflight}, errors.New("ACP deadline required")
	}
	workspace, err := filepath.EvalSymlinks(t.Workspace)
	if err != nil || workspace != t.Workspace {
		return TurnObservation{FailureKind: FailurePreflight}, errors.New("registered project workspace unavailable or changed")
	}
	info, err := os.Stat(t.Profile.Home)
	if err != nil || !info.IsDir() {
		return TurnObservation{FailureKind: FailurePreflight}, errors.New("configured profile home unavailable")
	}
	if _, err := VerifyRoleLaunchWithBlockedPaths(t.Profile.Command, t.Artelctl, t.BlockedPaths...); err != nil {
		return TurnObservation{FailureKind: FailureSpawn}, fmt.Errorf("configured ACP command unavailable: %w", err)
	}
	obs, err := runSupervised(ctx, t)
	if obs.HandoffClearance == HandoffClearanceClear && (err != nil || ctx.Err() != nil) {
		obs.HandoffClearance = HandoffClearanceUnknown
	}
	return obs, err
}
