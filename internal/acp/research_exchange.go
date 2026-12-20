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
	confirmedMode string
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
			if wireErr := c.drainResearchFrames(); wireErr != nil {
				return wireErr
			}
			return err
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
	f, err := decodeRPCFrame(raw)
	if err != nil || f.Method == "" {
		return errWire
	}
	return c.incoming(f)
}

func (x *researchExchange) checkUpdate(f frame, sessionID string) error {
	if len(x.desired) == 0 || f.Method != "session/update" {
		return nil
	}
	var update struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			Kind          string   `json:"sessionUpdate"`
			ConfigOptions []option `json:"configOptions"`
			CurrentModeID string   `json:"currentModeId"`
		} `json:"update"`
	}
	if json.Unmarshal(f.Params, &update) != nil || !validStrictFrameJSON(f.Params, jsonCtxAny) {
		return ErrResearchPolicyLost
	}
	if update.SessionID != sessionID {
		return nil
	}
	switch update.Update.Kind {
	case "config_option_update":
		if len(f.ID) != 0 || !x.matches(update.Update.ConfigOptions) {
			return ErrResearchPolicyLost
		}
		x.confirmMode(update.Update.ConfigOptions)
	case "current_mode_update":
		if len(f.ID) != 0 || x.confirmedMode == "" || update.Update.CurrentModeID != x.confirmedMode {
			return ErrResearchPolicyLost
		}
	}
	return nil
}

// A legacy mode update carries a value without an option ID. It confirms the
// sandbox only when the option matches the sandbox and is the only mode.
func (x *researchExchange) confirmMode(options []option) {
	x.confirmedMode = ""
	for _, opt := range options {
		if opt.Category != "mode" && opt.ID != "mode" {
			continue
		}
		if opt.ID != x.sandbox.ID || x.confirmedMode != "" {
			x.confirmedMode = ""
			return
		}
		x.confirmedMode = x.sandbox.Value
	}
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
