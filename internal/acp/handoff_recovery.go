package acp

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// HandoffClearance summarizes what one ACP run proved about tool operations
// and permission answers. Its zero value is unknown: unknown neither proves
// clearance nor by itself blocks server-side handoff recovery. Denied and veto
// block recovery; clear additionally requires a trusted complete signal and a
// matching observed sequence.
type HandoffClearance uint8

const (
	HandoffClearanceUnknown HandoffClearance = iota
	HandoffClearanceDenied
	HandoffClearanceClear
	// HandoffClearanceVeto marks an observed operation failure or an ambiguous
	// terminal prompt response that must block recovery independently of
	// telemetry completeness.
	HandoffClearanceVeto
)

func (c HandoffClearance) String() string {
	switch c {
	case HandoffClearanceDenied:
		return "denied"
	case HandoffClearanceClear:
		return "clear"
	case HandoffClearanceVeto:
		return "veto"
	default:
		return "unknown"
	}
}

const (
	maxHandoffRecoveryCalls       = 1024
	maxHandoffRecoveryCallIDBytes = 256
	maxHandoffRecoveryKindBytes   = 256
)

type handoffCallState struct {
	kind     string
	status   string
	terminal bool
}

// handoffRecoveryObserver watches raw ACP frames in memory for one run. It
// keeps only operation identifiers, kinds and statuses; dialogue, prompts and
// tool output are never retained. ACP v1 has no mandatory "approved" field
// for session/request_permission: Artel always answers with outcome
// "cancelled", which is a structured denial. A false "approved" field, if an
// adapter ever emits one, is additional denial evidence and is never required.
type handoffRecoveryObserver struct {
	complete             bool
	denied               bool
	veto                 bool
	uncertain            bool
	initConfirmed        bool
	sessionID            string
	sessionConfirmed     bool
	loadAttempted        bool
	pendingLoadSessionID string
	configConfirmed      int
	prompts              int
	stopReason           string
	calls                map[string]handoffCallState
}

func newHandoffRecoveryObserver(complete bool) *handoffRecoveryObserver {
	return &handoffRecoveryObserver{
		complete: complete,
		calls:    make(map[string]handoffCallState),
	}
}

func (o *handoffRecoveryObserver) fail() {
	if o != nil {
		o.uncertain = true
	}
}

func (o *handoffRecoveryObserver) observeDenied() {
	if o != nil {
		o.denied = true
	}
}

func (o *handoffRecoveryObserver) clearance() HandoffClearance {
	if o == nil {
		return HandoffClearanceUnknown
	}
	if o.denied {
		return HandoffClearanceDenied
	}
	if o.veto {
		return HandoffClearanceVeto
	}
	if !o.complete || o.uncertain || !o.initConfirmed || !o.sessionConfirmed ||
		o.configConfirmed == 0 || o.prompts != 1 || o.stopReason != "end_turn" {
		return HandoffClearanceUnknown
	}
	for _, call := range o.calls {
		if !call.terminal || call.status != "completed" {
			return HandoffClearanceUnknown
		}
	}
	return HandoffClearanceClear
}

func (o *handoffRecoveryObserver) observeRequest(method string, params object) {
	if o == nil {
		return
	}
	switch method {
	case "initialize":
	case "session/load":
		o.loadAttempted = true
		id, _ := params["sessionId"].(string)
		if id == "" || len(id) > 1024 {
			o.uncertain = true
			return
		}
		o.pendingLoadSessionID = id
	case "session/new":
		if o.loadAttempted || o.sessionConfirmed {
			// A failed load fallback or a second session is not an
			// unambiguous single-session negotiation. Discard the superseded
			// session attribution so updates and failures of the active
			// replacement session are not treated as foreign; sticky denial,
			// veto and uncertainty stay intact.
			o.uncertain = true
			o.resetSessionAttribution()
		}
	case "session/set_config_option":
		if !o.ownsSession(objectString(params, "sessionId")) {
			o.uncertain = true
		}
	case "session/prompt":
		o.prompts++
		if o.prompts > 1 || !o.ownsSession(objectString(params, "sessionId")) {
			o.uncertain = true
		}
	default:
		o.uncertain = true
	}
}

func objectString(params object, key string) string {
	s, _ := params[key].(string)
	return s
}

func (o *handoffRecoveryObserver) ownsSession(id string) bool {
	if o.sessionConfirmed {
		return id != "" && id == o.sessionID
	}
	return o.loadAttempted && id != "" && id == o.pendingLoadSessionID
}

// resetSessionAttribution drops the superseded session confirmation and its
// negotiation state before a fallback or conflicting session response.
// Sticky denial, veto, uncertainty and tracked calls are preserved.
func (o *handoffRecoveryObserver) resetSessionAttribution() {
	o.sessionID = ""
	o.sessionConfirmed = false
	o.pendingLoadSessionID = ""
	o.configConfirmed = 0
}

var (
	handoffPermissionParamKeys = map[string]string{
		"SESSIONID": "sessionId",
		"TOOLCALL":  "toolCall",
		"OPTIONS":   "options",
		"APPROVED":  "approved",
	}
	handoffUpdateParamKeys = map[string]string{
		"SESSIONID": "sessionId",
		"UPDATE":    "update",
	}
	handoffUpdateKeys = map[string]string{
		"SESSIONUPDATE": "sessionUpdate",
		"TOOLCALLID":    "toolCallId",
		"KIND":          "kind",
		"STATUS":        "status",
		"APPROVED":      "approved",
	}
	handoffInitResultKeys = map[string]string{
		"PROTOCOLVERSION":   "protocolVersion",
		"AGENTCAPABILITIES": "agentCapabilities",
	}
	handoffSessionResultKeys = map[string]string{
		"SESSIONID":     "sessionId",
		"CONFIGOPTIONS": "configOptions",
	}
	handoffPromptResultKeys = map[string]string{
		"STOPREASON": "stopReason",
		"APPROVED":   "approved",
	}
)

func handoffStrictFields(raw []byte, keys map[string]string) (map[string]json.RawMessage, bool) {
	if len(raw) == 0 || !utf8.Valid(raw) || !validStrictFrameJSON(raw, jsonCtxAny) {
		return nil, false
	}
	return researchFields(raw, keys)
}

// handoffRawMemberValues returns direct object member values whose key matches
// name case-insensitively without rejecting duplicate or opaque nested data.
// Denial and terminal-ambiguity scanning use it so strict validation of
// unrelated tool data cannot hide evidence the RPC client acts on.
func handoffRawMemberValues(raw []byte, name string) []json.RawMessage {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil
	}
	var values []json.RawMessage
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return nil
		}
		if strings.EqualFold(key, name) {
			values = append(values, value)
		}
	}
	return values
}

func handoffLiteralFalse(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "false"
}

// handoffUpdateApprovedFalse finds approved:false inside params.update even
// when opaque tool data or duplicate keys make the whole update fail strict
// validation.
func handoffUpdateApprovedFalse(raw []byte) bool {
	for _, params := range handoffRawMemberValues(raw, "params") {
		for _, update := range handoffRawMemberValues(params, "update") {
			for _, approved := range handoffRawMemberValues(update, "approved") {
				if handoffLiteralFalse(approved) {
					return true
				}
			}
		}
	}
	return false
}

func handoffResultApprovedFalse(raw []byte) bool {
	for _, result := range handoffRawMemberValues(raw, "result") {
		for _, approved := range handoffRawMemberValues(result, "approved") {
			if handoffLiteralFalse(approved) {
				return true
			}
		}
	}
	return false
}

// observeLenientEvidence records denial and explicit tool-failure evidence the
// RPC client acts on even when strict whole-frame validation rejects opaque
// nested tool data or later call-tracking checks fail. History replayed by
// session/load and updates provably belonging to another session are not new
// operation evidence for this turn.
func (o *handoffRecoveryObserver) observeLenientEvidence(currentMethod string, f frame, raw []byte, permissionApproved bool) {
	if f.Method == "session/request_permission" && !permissionApproved {
		// Unapproved permission requests are answered with cancelled.
		o.denied = true
	}
	if f.Method == "session/update" && currentMethod != "session/load" {
		if handoffUpdateApprovedFalse(raw) {
			o.denied = true
		}
		o.observeLenientFailedTool(raw)
	}
	if f.Method == "" && currentMethod == "session/prompt" && handoffResultApprovedFalse(raw) {
		o.denied = true
	}
}

// observeLenientFailedTool records an explicit failed tool_call or
// tool_call_update before strict payload validation and call tracking can
// return uncertain. Skipping is limited to session ids provably different from
// the confirmed session; an unconfirmed session cannot attribute the failure
// elsewhere and stays fail-closed.
func (o *handoffRecoveryObserver) observeLenientFailedTool(raw []byte) {
	for _, params := range handoffRawMemberValues(raw, "params") {
		if o.onlyForeignSessionIDs(params) {
			continue
		}
		for _, update := range handoffRawMemberValues(params, "update") {
			if handoffUpdateGuardianDenied(update) {
				o.denied = true
			}
			if handoffUpdateFailedTool(update) {
				o.veto = true
			}
		}
	}
}

func handoffUpdateGuardianDenied(raw json.RawMessage) bool {
	if !handoffUpdateIsToolEvent(raw) {
		return false
	}
	guardian := false
	for _, id := range handoffRawStringValues(raw, "toolCallId") {
		if strings.HasPrefix(id, "guardian_assessment:") {
			guardian = true
			break
		}
	}
	if !guardian {
		return false
	}
	for _, field := range []string{"rawOutput", "rawInput"} {
		for _, out := range handoffRawMemberValues(raw, field) {
			for _, review := range handoffRawMemberValues(out, "review") {
				for _, status := range handoffRawStringValues(review, "status") {
					if status == "timedOut" || status == "denied" || status == "aborted" {
						return true
					}
				}
			}
		}
	}
	return false
}

func handoffUpdateIsToolEvent(raw json.RawMessage) bool {
	for _, kind := range handoffRawStringValues(raw, "sessionUpdate") {
		if kind == "tool_call" || kind == "tool_call_update" {
			return true
		}
	}
	return false
}

func (o *handoffRecoveryObserver) onlyForeignSessionIDs(params []byte) bool {
	if !o.sessionConfirmed || o.sessionID == "" {
		return false
	}
	members := handoffRawMemberValues(params, "sessionId")
	if len(members) == 0 {
		return false
	}
	for _, member := range members {
		var id string
		if json.Unmarshal(member, &id) != nil || id == "" || id == o.sessionID {
			return false
		}
	}
	return true
}

func handoffRawStringValues(raw []byte, name string) []string {
	var values []string
	for _, member := range handoffRawMemberValues(raw, name) {
		var value string
		if json.Unmarshal(member, &value) == nil {
			values = append(values, value)
		}
	}
	return values
}

func handoffUpdateFailedTool(raw json.RawMessage) bool {
	if !handoffUpdateIsToolEvent(raw) {
		return false
	}
	for _, status := range handoffRawStringValues(raw, "status") {
		if status == "failed" {
			return true
		}
	}
	return false
}

func (o *handoffRecoveryObserver) observeFrame(currentMethod string, f frame, raw []byte) {
	o.observeFrameWithPermission(currentMethod, f, raw, false)
}

func (o *handoffRecoveryObserver) observeFrameWithPermission(currentMethod string, f frame, raw []byte, permissionApproved bool) {
	if o == nil {
		return
	}
	o.observeLenientEvidence(currentMethod, f, raw, permissionApproved)
	if f.Method == "session/request_permission" && permissionApproved {
		// Artel approved a strictly scoped single-use allow_once for its own
		// attached MCP server tool; do not mark the turn denied or uncertain.
		return
	}
	terminalPromptResponse := currentMethod == "session/prompt" && f.Method == ""
	fields, ok := handoffStrictFields(raw, frameCanonicalKeys)
	if !ok || fields["jsonrpc"] == nil {
		if terminalPromptResponse {
			o.veto = true
		}
		o.uncertain = true
		return
	}
	if f.Method != "" {
		o.observeRequestFrame(currentMethod, f, fields)
		return
	}
	if fields["id"] == nil || fields["method"] != nil || fields["params"] != nil ||
		fields["error"] != nil || fields["result"] == nil {
		if terminalPromptResponse {
			o.veto = true
		}
		o.uncertain = true
		return
	}
	o.observeResponse(currentMethod, fields["result"])
}

func (o *handoffRecoveryObserver) observeRequestFrame(currentMethod string, f frame, fields map[string]json.RawMessage) {
	if fields["result"] != nil || fields["error"] != nil {
		o.uncertain = true
		return
	}
	if len(f.ID) == 0 {
		if f.Method != "session/update" {
			o.uncertain = true
			return
		}
		o.observeUpdate(currentMethod, fields["params"])
		return
	}
	o.observeIncomingRequest(f, fields["params"])
}

func (o *handoffRecoveryObserver) observeIncomingRequest(f frame, paramsRaw json.RawMessage) {
	if f.Method != "session/request_permission" {
		// Any other client method is outside this observer's complete contract.
		o.uncertain = true
		return
	}
	// Unapproved permission requests are answered with outcome cancelled.
	// Record denial before validating opaque params or session ownership so a
	// cancellation the client sends is never downgraded to harmless unknown.
	o.denied = true
	fields, ok := handoffStrictFields(paramsRaw, handoffPermissionParamKeys)
	if !ok {
		o.uncertain = true
		return
	}
	denied, valid := handoffApprovedFlag(fields["approved"])
	if !valid {
		o.uncertain = true
	} else if denied {
		o.denied = true
	}
	id := researchString(fields["sessionId"])
	if id == "" || !o.ownsSession(id) {
		o.uncertain = true
	}
}

func (o *handoffRecoveryObserver) observeUpdate(currentMethod string, paramsRaw json.RawMessage) {
	fields, ok := handoffStrictFields(paramsRaw, handoffUpdateParamKeys)
	if !ok {
		o.uncertain = true
		return
	}
	sessionID := researchString(fields["sessionId"])
	if sessionID == "" || fields["update"] == nil {
		o.uncertain = true
		return
	}
	if currentMethod == "session/load" {
		// History replayed by session/load is not new operation evidence.
		if !o.ownsSession(sessionID) {
			o.uncertain = true
		}
		return
	}
	update, ok := handoffStrictFields(fields["update"], handoffUpdateKeys)
	if !ok {
		o.uncertain = true
		return
	}
	kind := researchString(update["sessionUpdate"])
	if kind == "" {
		o.uncertain = true
		return
	}
	if denied, valid := handoffApprovedFlag(update["approved"]); !valid {
		o.uncertain = true
	} else if denied {
		o.denied = true
	}
	if currentMethod != "session/prompt" {
		if (kind == "tool_call" || kind == "tool_call_update") &&
			researchString(update["status"]) == "failed" && o.ownsSession(sessionID) {
			o.veto = true
		}
		o.observeSetupUpdate(sessionID, kind)
		return
	}
	if !o.sessionConfirmed || sessionID != o.sessionID {
		o.uncertain = true
		return
	}
	o.observePromptUpdate(kind, update)
}

func (o *handoffRecoveryObserver) observeSetupUpdate(sessionID, kind string) {
	if kind == "tool_call" || kind == "tool_call_update" {
		o.uncertain = true
		return
	}
	if !handoffBenignUpdate(kind) {
		o.uncertain = true
		return
	}
	if o.sessionConfirmed && sessionID != o.sessionID {
		o.uncertain = true
	}
}

func handoffBenignUpdate(kind string) bool {
	switch kind {
	case "user_message_chunk", "agent_message_chunk", "agent_thought_chunk",
		"plan", "available_commands_update", "usage_update", "session_info_update",
		"current_mode_update", "config_option_update":
		return true
	default:
		return false
	}
}

func (o *handoffRecoveryObserver) observePromptUpdate(kind string, update map[string]json.RawMessage) {
	switch kind {
	case "tool_call", "tool_call_update":
		o.observeToolUpdate(kind, update)
	case "current_mode_update", "config_option_update":
		// A mid-prompt mode or configuration change invalidates the negotiated
		// operation contract.
		o.uncertain = true
	case "user_message_chunk", "agent_message_chunk", "agent_thought_chunk",
		"plan", "available_commands_update", "usage_update", "session_info_update":
	default:
		o.uncertain = true
	}
}

func validHandoffToolStatus(status string) bool {
	switch status {
	case "pending", "in_progress", "completed", "failed":
		return true
	default:
		return false
	}
}

func handoffTerminalStatus(status string) bool {
	return status == "completed" || status == "failed"
}

func handoffToolStatusAdvances(before, after string) bool {
	switch before {
	case "", "pending":
		return true
	case "in_progress":
		return after == "in_progress" || after == "completed" || after == "failed"
	default:
		return false
	}
}

func handoffToolFields(fields map[string]json.RawMessage) (id, kind, status string, ok bool) {
	id = researchString(fields["toolCallId"])
	if id == "" || len(id) > maxHandoffRecoveryCallIDBytes {
		return "", "", "", false
	}
	if raw := fields["kind"]; raw != nil {
		kind = researchString(raw)
		if kind == "" || len(kind) > maxHandoffRecoveryKindBytes {
			return "", "", "", false
		}
	}
	if raw := fields["status"]; raw != nil {
		status = researchString(raw)
		if !validHandoffToolStatus(status) {
			return "", "", "", false
		}
	}
	return id, kind, status, true
}

func (o *handoffRecoveryObserver) observeToolUpdate(kind string, fields map[string]json.RawMessage) {
	id, callKind, status, ok := handoffToolFields(fields)
	if !ok {
		o.uncertain = true
		return
	}
	if kind == "tool_call" {
		o.startToolCall(id, callKind, status)
		return
	}
	o.advanceToolCall(id, callKind, status)
}

func (o *handoffRecoveryObserver) startToolCall(id, callKind, status string) {
	if _, known := o.calls[id]; known || len(o.calls) >= maxHandoffRecoveryCalls {
		o.uncertain = true
		return
	}
	if status == "failed" {
		o.veto = true
	}
	o.calls[id] = handoffCallState{kind: callKind, status: status, terminal: handoffTerminalStatus(status)}
}

func (o *handoffRecoveryObserver) advanceToolCall(id, callKind, status string) {
	current, known := o.calls[id]
	if !known || current.terminal {
		o.uncertain = true
		return
	}
	if callKind != "" {
		if current.kind != "" && current.kind != callKind {
			o.uncertain = true
			return
		}
		current.kind = callKind
	}
	if status != "" {
		if !handoffToolStatusAdvances(current.status, status) {
			o.uncertain = true
			return
		}
		current.status = status
		if handoffTerminalStatus(status) {
			current.terminal = true
			if status == "failed" {
				o.veto = true
			}
		}
	}
	o.calls[id] = current
}

func (o *handoffRecoveryObserver) observeResponse(method string, resultRaw json.RawMessage) {
	switch method {
	case "initialize":
		o.observeInitResponse(resultRaw)
	case "session/load":
		o.observeLoadResponse(resultRaw)
	case "session/new":
		o.observeNewSessionResponse(resultRaw)
	case "session/set_config_option":
		o.observeConfigResponse(resultRaw)
	case "session/prompt":
		o.observePromptResponse(resultRaw)
	default:
		o.uncertain = true
	}
}

func (o *handoffRecoveryObserver) observeInitResponse(resultRaw json.RawMessage) {
	fields, ok := handoffStrictFields(resultRaw, handoffInitResultKeys)
	if !ok || strings.TrimSpace(string(fields["protocolVersion"])) != "1" {
		o.uncertain = true
		return
	}
	o.initConfirmed = true
}

func (o *handoffRecoveryObserver) observeLoadResponse(resultRaw json.RawMessage) {
	fields, ok := handoffStrictFields(resultRaw, handoffSessionResultKeys)
	if !ok || !handoffNonEmptyArray(fields["configOptions"]) || o.pendingLoadSessionID == "" {
		o.uncertain = true
		return
	}
	if raw := fields["sessionId"]; raw != nil && researchString(raw) != o.pendingLoadSessionID {
		o.uncertain = true
		return
	}
	if o.sessionConfirmed && o.sessionID != o.pendingLoadSessionID {
		o.uncertain = true
		return
	}
	o.sessionID = o.pendingLoadSessionID
	o.sessionConfirmed = true
}

func (o *handoffRecoveryObserver) observeNewSessionResponse(resultRaw json.RawMessage) {
	fields, ok := handoffStrictFields(resultRaw, handoffSessionResultKeys)
	if !ok {
		o.uncertain = true
		return
	}
	id := researchString(fields["sessionId"])
	if id == "" || len(id) > 1024 {
		o.uncertain = true
		return
	}
	if o.sessionConfirmed && o.sessionID != id {
		// The new response conflicts with a stale confirmation; attribute
		// the active session to the new ID instead of retaining the old one.
		o.uncertain = true
		o.resetSessionAttribution()
	}
	if o.loadAttempted {
		o.uncertain = true
	}
	o.sessionID = id
	o.sessionConfirmed = true
}

func (o *handoffRecoveryObserver) observeConfigResponse(resultRaw json.RawMessage) {
	fields, ok := handoffStrictFields(resultRaw, handoffSessionResultKeys)
	if !ok || !handoffNonEmptyArray(fields["configOptions"]) || !o.sessionConfirmed {
		o.uncertain = true
		return
	}
	o.configConfirmed++
}

func (o *handoffRecoveryObserver) observePromptResponse(resultRaw json.RawMessage) {
	fields, ok := handoffStrictFields(resultRaw, handoffPromptResultKeys)
	if !ok {
		// Recovery needs an unambiguous terminal response; ordinary handoff
		// classification still uses the permissive decoder.
		o.veto = true
		o.uncertain = true
		return
	}
	if denied, valid := handoffApprovedFlag(fields["approved"]); !valid {
		o.veto = true
		o.uncertain = true
	} else if denied {
		o.denied = true
	}
	stop := researchString(fields["stopReason"])
	if stop == "" {
		o.veto = true
		o.uncertain = true
		return
	}
	o.stopReason = stop
}

func handoffNonEmptyArray(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return false
	}
	var items []json.RawMessage
	if json.Unmarshal(trimmed, &items) != nil {
		return false
	}
	return len(items) > 0
}

func handoffApprovedFlag(raw json.RawMessage) (denied, valid bool) {
	if raw == nil {
		return false, true
	}
	switch strings.TrimSpace(string(raw)) {
	case "false":
		return true, true
	case "true":
		return false, true
	default:
		return false, false
	}
}
