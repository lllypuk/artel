package acp

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// HandoffClearance summarizes whether one ACP run produced complete evidence
// that every tool operation succeeded and no permission was denied. Its zero
// value is unknown so callers fail closed unless a trusted profile declared a
// complete operation signal and the observed sequence matched it.
type HandoffClearance uint8

const (
	HandoffClearanceUnknown HandoffClearance = iota
	HandoffClearanceDenied
	HandoffClearanceClear
)

func (c HandoffClearance) String() string {
	switch c {
	case HandoffClearanceDenied:
		return "denied"
	case HandoffClearanceClear:
		return "clear"
	default:
		return "unknown"
	}
}

const (
	maxHandoffRecoveryCalls       = 1024
	maxHandoffRecoveryCallIDBytes = 256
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

func (o *handoffRecoveryObserver) clearance() HandoffClearance {
	if o == nil {
		return HandoffClearanceUnknown
	}
	if o.denied {
		return HandoffClearanceDenied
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
			// unambiguous single-session negotiation.
			o.uncertain = true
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

func (o *handoffRecoveryObserver) observeFrame(currentMethod string, f frame, raw []byte) {
	if o == nil {
		return
	}
	fields, ok := handoffStrictFields(raw, frameCanonicalKeys)
	if !ok || fields["jsonrpc"] == nil {
		o.uncertain = true
		return
	}
	if f.Method != "" {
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
		return
	}
	if fields["id"] == nil || fields["method"] != nil || fields["params"] != nil ||
		fields["error"] != nil || fields["result"] == nil {
		o.uncertain = true
		return
	}
	o.observeResponse(currentMethod, fields["result"])
}

func (o *handoffRecoveryObserver) observeIncomingRequest(f frame, paramsRaw json.RawMessage) {
	if f.Method != "session/request_permission" {
		// Any other client method is outside this observer's complete contract.
		o.uncertain = true
		return
	}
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
		return
	}
	// Our client answers every permission request with outcome cancelled.
	o.denied = true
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
		if kind == "" {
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
		o.uncertain = true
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
				o.uncertain = true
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
	if id == "" || len(id) > 1024 || (o.sessionConfirmed && o.sessionID != id) {
		o.uncertain = true
		return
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
		o.uncertain = true
		return
	}
	if denied, valid := handoffApprovedFlag(fields["approved"]); !valid {
		o.uncertain = true
	} else if denied {
		o.denied = true
	}
	stop := researchString(fields["stopReason"])
	if stop == "" {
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
