package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
)

// The scanner has one reader. The RPC caller processes frames and performs
// all writes, including permission denials, in wire order. Only the durable
// BeforePrompt callback runs concurrently with that processing.
type researchExchange struct {
	frames        chan []byte
	readError     error
	stop          func()
	sandbox       *Option
	desired       []desiredOption
	modelID       string
	trackingMode  bool
	mode          researchModeSelection
	requestedMode string
}

type researchModeSelection struct {
	id       string
	category string
	value    string
}

func newResearchExchange(ctx context.Context, scanner *bufio.Scanner, sandbox *Option, stop func()) *researchExchange {
	exchange := &researchExchange{frames: make(chan []byte, 1), sandbox: sandbox, stop: stop}
	go func() {
		defer close(exchange.frames)
		for scanner.Scan() {
			select {
			case exchange.frames <- bytes.Clone(scanner.Bytes()):
			case <-ctx.Done():
				exchange.readError = errTransportClosed
				return
			}
		}
		exchange.readError = scannerError(scanner)
	}()
	return exchange
}

func (c *rpc) waitResearchGate(gate func(string, SessionInfo) error, sessionID string) error {
	if err := c.drainResearchFrames(); err != nil {
		return err
	}
	if gate == nil {
		return nil
	}
	done := make(chan error, 1)
	info := c.obs.SessionInfo
	go func() { done <- gate(sessionID, info) }()
	for {
		select {
		case err := <-done:
			// Give already available updates precedence over admission to
			// write session/prompt even if the gate completed concurrently.
			return errors.Join(err, c.drainResearchFrames())
		case raw, ok := <-c.research.frames:
			if err := c.handleResearchGateFrame(raw, ok); err != nil {
				c.research.stop()
				// The callback owns the setup -> running transaction. Wait
				// for its result before the queue chooses a terminal state.
				return errors.Join(err, <-done)
			}
		}
	}
}

func (c *rpc) drainResearchFrames() error {
	for {
		select {
		case raw, ok := <-c.research.frames:
			if err := c.handleResearchGateFrame(raw, ok); err != nil {
				return err
			}
		default:
			return nil
		}
	}
}

func (c *rpc) handleResearchGateFrame(raw []byte, ok bool) error {
	if !ok {
		return c.research.readError
	}
	f, err := decodeResearchFrame(raw)
	if err != nil || f.Method == "" {
		return errWire
	}
	return c.incoming(f, "", false)
}

var researchParamsKeys = map[string]string{"SESSIONID": "sessionId", "UPDATE": "update"}

var researchUpdateKeys = map[string]string{
	"SESSIONUPDATE": "sessionUpdate",
	"CONFIGOPTIONS": "configOptions",
	"CURRENTMODEID": "currentModeId",
}

func decodeResearchFrame(raw []byte) (frame, error) {
	f, err := decodeRPCFrame(raw)
	if err != nil {
		return frame{}, err
	}
	fields, ok := researchFields(raw, frameCanonicalKeys)
	if !ok {
		return frame{}, errWire
	}
	if fields["method"] != nil {
		if !validStrictFrameJSON(fields["method"], jsonCtxNonEmptyString) ||
			fields["result"] != nil || fields["error"] != nil ||
			(f.Method == "session/update" && fields["id"] != nil) {
			return frame{}, errWire
		}
	} else if fields["id"] == nil || (fields["result"] == nil) == (fields["error"] == nil) || fields["params"] != nil {
		return frame{}, errWire
	}
	return f, nil
}

// Only fields that route the exchange or carry policy have ACP semantics here.
// The remaining values may be tool-specific JSON and stay opaque.
func researchFields(raw []byte, keys map[string]string) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	start, err := dec.Token()
	if err != nil || start != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := token.(string)
		if !ok {
			return nil, false
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, false
		}
		if canonical, tracked := keys[foldKey(key)]; tracked {
			if key != canonical || fields[key] != nil {
				return nil, false
			}
			fields[key] = value
		}
	}
	end, err := dec.Token()
	return fields, err == nil && end == json.Delim('}')
}

func (x *researchExchange) checkUpdate(f frame, sessionID string) error {
	if !x.trackingMode || f.Method != "session/update" {
		return nil
	}
	params, ok := researchFields(f.Params, researchParamsKeys)
	id := researchString(params["sessionId"])
	if !ok || id == "" {
		return ErrResearchPolicyLost
	}
	if id != sessionID {
		return nil
	}
	update, ok := researchFields(params["update"], researchUpdateKeys)
	kind := researchString(update["sessionUpdate"])
	if !ok || kind == "" {
		return ErrResearchPolicyLost
	}
	switch kind {
	case "config_option_update":
		var options []option
		raw := update["configOptions"]
		if len(f.ID) != 0 || !validStrictFrameJSON(raw, jsonCtxConfigOptionsArray) ||
			json.Unmarshal(raw, &options) != nil || !x.checkModeUpdate(options) ||
			(len(x.desired) != 0 && !x.matches(options)) {
			return ErrResearchPolicyLost
		}
	case "current_mode_update":
		if len(f.ID) != 0 || !x.checkModeValue(researchString(update["currentModeId"])) {
			return ErrResearchPolicyLost
		}
	}
	return nil
}

func researchString(raw json.RawMessage) string {
	var value string
	if !validStrictFrameJSON(raw, jsonCtxNonEmptyString) || json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}

func (x *researchExchange) startModeTracking(options []option) error {
	mode, ok := selectResearchMode(options)
	if !ok {
		return ErrResearchPolicyUnconfirmed
	}
	x.mode = mode
	x.trackingMode = true
	return nil
}

// The semantic mode is independent of the named sandbox option. A missing
// mode is valid, but adding or removing it later changes the session contract.
func selectResearchMode(options []option) (researchModeSelection, bool) {
	var mode researchModeSelection
	for _, opt := range options {
		if opt.Category != "mode" && opt.ID != "mode" {
			continue
		}
		value, ok := opt.Current.(string)
		if mode.id != "" || opt.ID == "" || !ok || value == "" {
			return researchModeSelection{}, false
		}
		if !(session{Options: options}).matches(desiredOption{id: opt.ID, value: value}, true) {
			return researchModeSelection{}, false
		}
		mode = researchModeSelection{id: opt.ID, category: opt.Category, value: value}
	}
	return mode, true
}

func (x *researchExchange) confirmModeResponse(options []option) bool {
	mode, ok := selectResearchMode(options)
	expected := x.mode
	if x.requestedMode != "" {
		expected.value = x.requestedMode
	}
	if !ok || mode != expected {
		return false
	}
	x.mode = mode
	x.requestedMode = ""
	return true
}

func (x *researchExchange) checkModeUpdate(options []option) bool {
	mode, ok := selectResearchMode(options)
	if !ok || mode.id != x.mode.id || mode.category != x.mode.category {
		return false
	}
	return mode.id == "" || x.checkModeValue(mode.value)
}

// An adapter may notify the client of the requested value before the response.
// Once observed, a subsequent return to the previous value is a reset.
func (x *researchExchange) checkModeValue(value string) bool {
	if value == "" || x.mode.id == "" {
		return false
	}
	if value == x.mode.value {
		return true
	}
	if value != x.requestedMode {
		return false
	}
	x.mode.value = value
	return true
}

func (x *researchExchange) matches(options []option) bool {
	modelID, err := resolveModelOptionID(options)
	if err != nil || modelID != x.modelID {
		return false
	}
	s := session{Options: options}
	for _, want := range x.desired {
		if !s.matches(want, true) {
			return false
		}
	}
	return true
}
