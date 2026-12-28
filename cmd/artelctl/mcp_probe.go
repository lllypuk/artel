package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"

	"github.com/lllypuk/artel/internal/local"
)

func decodeStrictProbeJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	return nil
}

const (
	mcpSmokeProbeMarker = "artel_mcp_smoke_probe_v1"
	mcpSmokeAckMarker   = "artel_mcp_smoke_ack_v1"
	mcpSmokePingTool    = "artel_smoke_ping"
)

type mcpSmokeProbeConfig struct {
	Marker  string `json:"marker"`
	Nonce   string `json:"nonce"`
	AckFile string `json:"ack_file"`
}

type mcpSmokeAckRecord struct {
	Marker string `json:"marker"`
	Nonce  string `json:"nonce"`
}

func loadMCPSmokeProbeConfig(probePath string) (mcpSmokeProbeConfig, error) {
	if !filepath.IsAbs(probePath) {
		return mcpSmokeProbeConfig{}, errors.New("probe-file must be an absolute path")
	}
	raw, err := local.ReadPrivateFile(probePath)
	if err != nil {
		return mcpSmokeProbeConfig{}, errors.New("cannot read private smoke probe file")
	}
	var cfg mcpSmokeProbeConfig
	if err := decodeStrictProbeJSON(raw, &cfg); err != nil {
		return mcpSmokeProbeConfig{}, errors.New("invalid smoke probe file")
	}
	if cfg.Marker != mcpSmokeProbeMarker || !isLowerHex64(cfg.Nonce) {
		return mcpSmokeProbeConfig{}, errors.New("invalid smoke probe marker or nonce")
	}
	if !filepath.IsAbs(cfg.AckFile) || filepath.Clean(cfg.AckFile) == filepath.Clean(probePath) {
		return mcpSmokeProbeConfig{}, errors.New("invalid smoke probe ack_file")
	}
	if filepath.Dir(filepath.Clean(cfg.AckFile)) != filepath.Dir(filepath.Clean(probePath)) {
		return mcpSmokeProbeConfig{}, errors.New("smoke probe ack_file must stay inside probe directory")
	}
	return cfg, nil
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func smokeProbeToolDefs() []mcpToolDef {
	return []mcpToolDef{
		{
			Name:        mcpSmokePingTool,
			Description: "Confirm live MCP connectivity by echoing the single-use smoke probe nonce.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"nonce": map[string]any{"type": "string"},
				},
				"required":             []string{"nonce"},
				"additionalProperties": false,
			},
		},
	}
}

func serveMCPProbeStdio(in io.Reader, out io.Writer, cfg mcpSmokeProbeConfig, status *mcpStatusWriter) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), mcpMaxFrameBytes)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if err := handleMCPProbeFrame(out, line, cfg, status); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func writeMCPProbeFrame(out io.Writer, resp mcpRPCResponse) error {
	raw, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	_, err = out.Write(append(raw, '\n'))
	return err
}

func handleMCPProbeFrame(out io.Writer, line []byte, cfg mcpSmokeProbeConfig, status *mcpStatusWriter) error {
	var req mcpRPCRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return writeMCPProbeFrame(out, mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &mcpRPCError{Code: -32700, Message: "invalid JSON"},
		})
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		if len(bytes.TrimSpace(req.ID)) == 0 {
			return nil
		}
		return writeMCPProbeFrame(out, mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &mcpRPCError{Code: -32600, Message: "invalid JSON-RPC request"},
		})
	}
	if len(bytes.TrimSpace(req.ID)) == 0 {
		// JSON-RPC notification (e.g. notifications/initialized): no response.
		return nil
	}
	status.recordMethod(req.Method)
	resp := dispatchMCPProbeRequest(req, cfg)
	return writeMCPProbeFrame(out, resp)
}

func dispatchMCPProbeRequest(req mcpRPCRequest, cfg mcpSmokeProbeConfig) mcpRPCResponse {
	switch req.Method {
	case "initialize":
		return mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": negotiateMCPProtocolVersion(req.Params),
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "artel-smoke-probe", "version": artelctlVersion},
			},
		}
	case "ping":
		return mcpRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": smokeProbeToolDefs()},
		}
	case "tools/call":
		return handleMCPProbeToolCall(req.ID, req.Params, cfg)
	default:
		return mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &mcpRPCError{Code: -32601, Message: "method not supported by smoke probe bridge"},
		}
	}
}

func decodeStrictProbeObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("JSON object required")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := kTok.(string)
		if !ok {
			return nil, errors.New("JSON object key must be string")
		}
		if _, dup := fields[key]; dup {
			return nil, errors.New("duplicate JSON key")
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		fields[key] = val
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, errors.New("trailing JSON data")
	}
	return fields, nil
}

func handleMCPProbeToolCall(id json.RawMessage, rawParams json.RawMessage, cfg mcpSmokeProbeConfig) mcpRPCResponse {
	fields, err := decodeStrictProbeObject(rawParams)
	if err != nil {
		return mcpRPCResponse{JSONRPC: "2.0", ID: id, Error: &mcpRPCError{Code: -32602, Message: "invalid tool call parameters"}}
	}
	for k := range fields {
		if k != "name" && k != "arguments" && k != "_meta" {
			return mcpRPCResponse{JSONRPC: "2.0", ID: id, Error: &mcpRPCError{Code: -32602, Message: "invalid tool call parameters"}}
		}
	}
	var toolName string
	if rawName, ok := fields["name"]; !ok || decodeStrictProbeJSON(rawName, &toolName) != nil {
		return mcpRPCResponse{JSONRPC: "2.0", ID: id, Error: &mcpRPCError{Code: -32602, Message: "invalid tool call parameters"}}
	}
	if toolName != mcpSmokePingTool {
		return mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: mcpToolCallResult{
				Content: []mcpContentBlock{{Type: "text", Text: `{"error":"tool not permitted in smoke probe mode"}`}},
				IsError: true,
			},
		}
	}
	rawArgs, ok := fields["arguments"]
	if !ok {
		return mcpProbeToolError(id, "artel_smoke_ping requires exactly one string argument: nonce")
	}
	argFields, err := decodeStrictProbeObject(rawArgs)
	if err != nil || len(argFields) != 1 {
		return mcpProbeToolError(id, "artel_smoke_ping requires exactly one string argument: nonce")
	}
	rawNonce, hasNonce := argFields["nonce"]
	var nonceVal string
	if !hasNonce || decodeStrictProbeJSON(rawNonce, &nonceVal) != nil || nonceVal != cfg.Nonce {
		return mcpProbeToolError(id, "smoke probe nonce mismatch")
	}
	ackBytes, err := json.Marshal(mcpSmokeAckRecord{Marker: mcpSmokeAckMarker, Nonce: cfg.Nonce})
	if err != nil {
		return mcpProbeToolError(id, "cannot encode smoke ack")
	}
	if err := local.WritePrivateFile(cfg.AckFile, ackBytes, false); err != nil {
		return mcpProbeToolError(id, "smoke probe ack already recorded or unavailable")
	}
	respText, _ := json.Marshal(map[string]any{"ok": true, "nonce": cfg.Nonce})
	return mcpRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: mcpToolCallResult{
			Content: []mcpContentBlock{{Type: "text", Text: string(respText)}},
		},
	}
}

func mcpProbeToolError(id json.RawMessage, msg string) mcpRPCResponse {
	payload, _ := json.Marshal(map[string]string{"error": msg})
	return mcpRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: mcpToolCallResult{
			Content: []mcpContentBlock{{Type: "text", Text: string(payload)}},
			IsError: true,
		},
	}
}
