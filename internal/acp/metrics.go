package acp

import (
	"bytes"
	"encoding/json"
	"math"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	AdapterCodex  = "codex"
	AdapterAgy    = "agy"
	AdapterPi     = "pi"
	AdapterClaude = "claude"
)

const (
	FailurePreflight  = "preflight"
	FailureSpawn      = "spawn"
	FailureInit       = "init"
	FailureSession    = "session"
	FailureConfig     = "config"
	FailureTimeout    = "timeout"
	FailureNonEndTurn = "non_end_turn"
	FailureRPCError   = "rpc_error"
	FailureWireError  = "wire_error"
)

const (
	RPCErrorCategoryUnknown                = "unknown"
	RPCErrorCategoryUnexpectedHTMLResponse = "unexpected_html_response"
)

const maxRPCErrorInspectBytes = 64 * 1024

// SafeRPCStage maps known ACP JSON-RPC method names to a fixed privacy-safe
// stage identifier. Unrecognized or empty methods map to "unknown".
func SafeRPCStage(method string) string {
	switch method {
	case "initialize":
		return "initialize"
	case "session/new":
		return "session_new"
	case "session/load":
		return "session_load"
	case "session/set_config_option":
		return "session_config"
	case "session/prompt":
		return "session_prompt"
	default:
		return "unknown"
	}
}

// classifyRPCErrorCategory inspects untrusted JSON-RPC error message/data
// strictly in memory and returns only a fixed privacy-safe enum value.
// It never retains, logs, or returns any fragment of the untrusted payload.
func classifyRPCErrorCategory(message string, data json.RawMessage) string {
	if containsHTMLDocumentMarker(message) {
		return RPCErrorCategoryUnexpectedHTMLResponse
	}
	if len(data) > 0 && jsonDataContainsHTMLDocumentMarker(data) {
		return RPCErrorCategoryUnexpectedHTMLResponse
	}
	return RPCErrorCategoryUnknown
}

func hasHTMLTagWithBoundary(low, tag string) bool {
	offset := 0
	for {
		idx := strings.Index(low[offset:], tag)
		if idx < 0 {
			return false
		}
		end := offset + idx + len(tag)
		if end < len(low) {
			switch low[end] {
			case '>', ' ', '\t', '\n', '\r', '/':
				return true
			}
		}
		offset += idx + len(tag)
		if offset >= len(low) {
			return false
		}
	}
}

func containsHTMLDocumentMarker(s string) bool {
	if len(s) == 0 {
		return false
	}
	if len(s) > maxRPCErrorInspectBytes {
		s = s[:maxRPCErrorInspectBytes]
	}
	low := strings.ToLower(s)
	if hasHTMLTagWithBoundary(low, "<!doctype html") {
		return true
	}
	hasStructuralTag := hasHTMLTagWithBoundary(low, "<head") ||
		hasHTMLTagWithBoundary(low, "<body") ||
		hasHTMLTagWithBoundary(low, "<title") ||
		hasHTMLTagWithBoundary(low, "</html>") ||
		hasHTMLTagWithBoundary(low, "</body>") ||
		hasHTMLTagWithBoundary(low, "</head>")
	if hasHTMLTagWithBoundary(low, "<html") && hasStructuralTag {
		return true
	}
	return (hasHTMLTagWithBoundary(low, "<head") && hasHTMLTagWithBoundary(low, "<body")) ||
		(hasHTMLTagWithBoundary(low, "<body") && hasHTMLTagWithBoundary(low, "</body>"))
}

// jsonDataContainsHTMLDocumentMarker inspects only JSON string values (never
// object keys) inside raw error.data without pre-truncating valid JSON tokens.
func jsonDataContainsHTMLDocumentMarker(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	const (
		maxTokens = 256
		maxBytes  = 256 * 1024
	)
	type frameKind int
	const (
		frameArray frameKind = iota
		frameObjectExpectKey
		frameObjectExpectVal
	)
	var stack []frameKind
	scannedBytes := 0
	for i := 0; i < maxTokens && scannedBytes < maxBytes; i++ {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		if d, isDelim := tok.(json.Delim); isDelim {
			switch d {
			case '{':
				if n := len(stack); n > 0 && stack[n-1] == frameObjectExpectVal {
					stack[n-1] = frameObjectExpectKey
				}
				stack = append(stack, frameObjectExpectKey)
			case '[':
				if n := len(stack); n > 0 && stack[n-1] == frameObjectExpectVal {
					stack[n-1] = frameObjectExpectKey
				}
				stack = append(stack, frameArray)
			case '}', ']':
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
			}
			continue
		}
		if n := len(stack); n > 0 && stack[n-1] == frameObjectExpectKey {
			// Object key: skip HTML classification and expect its value next.
			stack[n-1] = frameObjectExpectVal
			continue
		}
		if n := len(stack); n > 0 && stack[n-1] == frameObjectExpectVal {
			stack[n-1] = frameObjectExpectKey
		}
		if s, ok := tok.(string); ok {
			inspectLen := len(s)
			if inspectLen > maxRPCErrorInspectBytes {
				inspectLen = maxRPCErrorInspectBytes
			}
			scannedBytes += inspectLen
			if containsHTMLDocumentMarker(s) {
				return true
			}
		}
	}
	return false
}

// ProfileMeta holds privacy-safe profile attributes derived from configuration.
type ProfileMeta struct {
	Key        string
	Model      *string
	LevelID    *string
	LevelValue *string
}

// SessionInfo records sanitized adapter and session attributes from ACP setup.
type SessionInfo struct {
	Adapter        *string
	AdapterVersion *string
	SessionReused  bool
}

// Cost records a reported monetary cost with an explicit currency code.
type Cost struct {
	Amount   float64
	Currency string
}

// Usage records optional per-turn usage counters reported by an adapter.
type Usage struct {
	ModelCalls        *int64
	InputTokens       *int64
	OutputTokens      *int64
	CachedReadTokens  *int64
	CachedWriteTokens *int64
	ThoughtTokens     *int64
	TotalTokens       *int64
	Cost              *Cost
}

// TurnObservation captures privacy-safe metadata, outcome, and reported usage
// observed during a single ACP turn execution.
type TurnObservation struct {
	SessionInfo
	StopReason                *string
	FailureKind               string
	FailureStage              string
	RPCCode                   *int
	RPCErrorCategory          string
	SetupRetryable            bool
	SetupMissingModelOption   bool
	PromptStarted             bool
	PromptFinished            bool
	Usage                     Usage
	PrePromptSessionCost      *Cost
	SessionCost               *Cost
	ExplicitTurnCost          bool
	HandoffClearance          HandoffClearance
	ArtelTransport            string
	LoadFallback              bool
	PermissionApprovals       int
	PermissionDenials         int
	PermissionConnectDenials  int
	PermissionPromptDenials   int
	PermissionDeniedArtelMCP  int
	PermissionDeniedNonArtel  int
	AdapterPermissionDenials  int
	AdapterPermissionTimeouts int
	ToolCallsObserved         int
	FailedToolCalls           int
	MCPAttached               bool
	setupTransportClosed      bool
}

// SafeMeta extracts only privacy-safe profile metadata for persistence.
func (p Profile) SafeMeta(cwd string) ProfileMeta {
	meta := ProfileMeta{
		Key:   p.Key(cwd),
		Model: SafeModel(p.Model),
	}
	if p.Level != nil {
		id := SafeLevelToken(p.Level.ID)
		val := SafeLevelToken(p.Level.Value)
		if id != nil && val != nil {
			meta.LevelID = id
			meta.LevelValue = val
		}
	}
	return meta
}

// RecognizeAdapter maps known ACP agentInfo names to canonical adapter slugs.
func RecognizeAdapter(name string) *string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "codex", "codex-acp", "@agentclientprotocol/codex-acp", "codex acp", "codex acp server":
		v := AdapterCodex
		return &v
	case "agy", "agy-acp", "antigravity", "antigravity-acp", "antigravity acp", "antigravity acp server":
		v := AdapterAgy
		return &v
	case "pi", "pi-acp", "openma-pi-acp", "@openma/pi-acp", "pi acp", "pi acp server":
		v := AdapterPi
		return &v
	case "claude-agent-acp", "@agentclientprotocol/claude-agent-acp", "@zed-industries/claude-agent-acp", "claude-code-acp", "@zed-industries/claude-code-acp":
		v := AdapterClaude
		return &v
	default:
		return nil
	}
}

// SafeCommandAdapter maps an unambiguous known ACP adapter command to a
// canonical adapter slug without executing the binary or revealing paths,
// arguments, or unrecognized executable names.
func SafeCommandAdapter(command []string) *string {
	exe := resolveCommandExecutable(command)
	if exe == "" {
		return nil
	}
	switch strings.ToLower(filepath.Base(exe)) {
	case "codex-acp":
		v := AdapterCodex
		return &v
	case "agy", "agy-acp", "antigravity", "antigravity-acp":
		v := AdapterAgy
		return &v
	case "claude-agent-acp", "claude-code-acp":
		v := AdapterClaude
		return &v
	case "openma-pi-acp", "pi-acp":
		v := AdapterPi
		return &v
	default:
		return nil
	}
}

func resolveCommandExecutable(command []string) string {
	if len(command) == 0 {
		return ""
	}
	i := 0
	if strings.ToLower(filepath.Base(command[0])) == "env" {
		i = 1
		for i < len(command) {
			arg := command[i]
			if arg == "--" {
				i++
				break
			}
			if arg == "-u" || arg == "--unset" || arg == "-C" || arg == "--chdir" {
				i += 2
				continue
			}
			if strings.HasPrefix(arg, "-") || strings.Contains(arg, "=") {
				i++
				continue
			}
			break
		}
	}
	if i >= len(command) {
		return ""
	}
	return command[i]
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func validVersionSuffix(s string) bool {
	if s == "" {
		return false
	}
	for _, seg := range strings.Split(s, ".") {
		if seg == "" {
			return false
		}
		for i := range len(seg) {
			b := seg[i]
			if !isASCIIAlphaNum(b) && b != '-' {
				return false
			}
		}
	}
	return true
}

// SafeVersion validates a strict numeric or semver-like version string.
func SafeVersion(v string) *string {
	if v == "" || len(v) > 64 || strings.Contains(v, "..") || v[0] < '0' || v[0] > '9' {
		return nil
	}
	core := v
	if i := strings.IndexByte(core, '+'); i >= 0 {
		if !validVersionSuffix(core[i+1:]) {
			return nil
		}
		core = core[:i]
	}
	if i := strings.IndexByte(core, '-'); i >= 0 {
		if !validVersionSuffix(core[i+1:]) {
			return nil
		}
		core = core[:i]
	}
	parts := strings.Split(core, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return nil
	}
	for _, part := range parts {
		if !isASCIIDigits(part) {
			return nil
		}
	}
	out := v
	return &out
}

func safeIdentifierSegment(s string) bool {
	if s == "" || !isASCIIAlphaNum(s[0]) {
		return false
	}
	for i := range len(s) {
		b := s[i]
		if !isASCIIAlphaNum(b) && b != '.' && b != '_' && b != '-' {
			return false
		}
	}
	return true
}

func safeModelSegment(s string) bool {
	base := s
	if openIdx := strings.IndexByte(s, '['); openIdx >= 0 {
		if !strings.HasSuffix(s, "]") {
			return false
		}
		tag := s[openIdx+1 : len(s)-1]
		if !safeIdentifierSegment(tag) {
			return false
		}
		base = s[:openIdx]
	}
	if base == "" || !isASCIIAlphaNum(base[0]) {
		return false
	}
	for i := range len(base) {
		b := base[i]
		if !isASCIIAlphaNum(b) && b != '.' && b != '_' && b != '-' && b != ':' && b != '@' {
			return false
		}
	}
	return true
}

// SafeModel validates a model identifier (including provider/model-id and
// context/variant suffixes such as sonnet[1m]) without filesystem paths.
func SafeModel(s string) *string {
	if s == "" || len(s) > 128 || strings.Contains(s, "..") {
		return nil
	}
	parts := strings.Split(s, "/")
	if len(parts) > 2 {
		return nil
	}
	for _, part := range parts {
		if !safeModelSegment(part) {
			return nil
		}
	}
	out := s
	return &out
}

// SafeLevelToken validates a reasoning/thinking config option ID or value.
func SafeLevelToken(s string) *string {
	if s == "" || len(s) > 64 || strings.Contains(s, "..") || !safeIdentifierSegment(s) {
		return nil
	}
	out := s
	return &out
}

// SafeStopReason validates known ACP session/prompt stopReason values.
func SafeStopReason(s string) *string {
	switch s {
	case "end_turn", "max_tokens", "max_turn_requests", "refusal", "cancelled":
		out := s
		return &out
	default:
		return nil
	}
}

// SafeCurrency validates a 3-letter uppercase ISO-style currency code.
func SafeCurrency(s string) (string, bool) {
	if len(s) != 3 {
		return "", false
	}
	for i := range 3 {
		if s[i] < 'A' || s[i] > 'Z' {
			return "", false
		}
	}
	return s, true
}

func parseAgentInfo(raw json.RawMessage) (adapter, version *string) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var info struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &info) != nil {
		return nil, nil
	}
	adapter = RecognizeAdapter(info.Name)
	if adapter == nil {
		return nil, nil
	}
	return adapter, SafeVersion(info.Version)
}

func parseNonNegInt(raw json.RawMessage) *int64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" || s[0] < '0' || s[0] > '9' {
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 {
		return nil
	}
	return &v
}

func parseCost(raw json.RawMessage) *Cost {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	amountRaw, ok := fields["amount"]
	if !ok {
		return nil
	}
	amountTrimmed := bytes.TrimSpace(amountRaw)
	if len(amountTrimmed) == 0 || amountTrimmed[0] < '0' || amountTrimmed[0] > '9' {
		return nil
	}
	var amount float64
	if json.Unmarshal(amountTrimmed, &amount) != nil || math.IsNaN(amount) || math.IsInf(amount, 0) || amount < 0 {
		return nil
	}
	currencyRaw, ok := fields["currency"]
	if !ok {
		return nil
	}
	var currency string
	if json.Unmarshal(currencyRaw, &currency) != nil {
		return nil
	}
	safeCurr, ok := SafeCurrency(currency)
	if !ok {
		return nil
	}
	return &Cost{Amount: amount, Currency: safeCurr}
}

func parsePromptUsage(usageRaw, topCostRaw json.RawMessage) (Usage, bool) {
	var u Usage
	trimmed := bytes.TrimSpace(usageRaw)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		var fields map[string]json.RawMessage
		if json.Unmarshal(trimmed, &fields) == nil {
			u.ModelCalls = parseNonNegInt(fields["modelCalls"])
			u.InputTokens = parseNonNegInt(fields["inputTokens"])
			u.OutputTokens = parseNonNegInt(fields["outputTokens"])
			u.CachedReadTokens = parseNonNegInt(fields["cachedReadTokens"])
			u.CachedWriteTokens = parseNonNegInt(fields["cachedWriteTokens"])
			u.ThoughtTokens = parseNonNegInt(fields["thoughtTokens"])
			u.TotalTokens = parseNonNegInt(fields["totalTokens"])
			u.Cost = parseCost(fields["cost"])
		}
	}
	if u.Cost == nil {
		u.Cost = parseCost(topCostRaw)
	}
	return u, u.Cost != nil
}

func parseUsageUpdateCost(params json.RawMessage, expectedSession string) *Cost {
	if len(bytes.TrimSpace(params)) == 0 {
		return nil
	}
	var payload struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			SessionUpdate string          `json:"sessionUpdate"`
			Cost          json.RawMessage `json:"cost"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &payload) != nil {
		return nil
	}
	if payload.Update.SessionUpdate != "usage_update" {
		return nil
	}
	if expectedSession == "" || payload.SessionID == "" || payload.SessionID != expectedSession {
		return nil
	}
	return parseCost(payload.Update.Cost)
}
