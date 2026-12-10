package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// All adapter output (including stderr, updates and remote error messages) is
// untrusted and may contain private content. Return only local diagnostics.
var errWire = errors.New("invalid or interrupted ACP exchange")

type rpc struct {
	in       *json.Encoder
	out      *bufio.Scanner
	sequence int
}
type frame struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code int `json:"code"`
	} `json:"error"`
}
type object = map[string]any

func (c *rpc) call(method string, params object, result any) error {
	c.sequence++
	if err := c.in.Encode(object{"jsonrpc": "2.0", "id": c.sequence, "method": method, "params": params}); err != nil {
		return errWire
	}
	for c.out.Scan() {
		var f frame
		if json.Unmarshal(c.out.Bytes(), &f) != nil || f.Version != "2.0" {
			return errWire
		}
		if f.Method != "" {
			if err := c.incoming(f); err != nil {
				return err
			}
			continue
		}
		if string(f.ID) != strconv.Itoa(c.sequence) {
			return errWire
		}
		if f.Error != nil {
			return fmt.Errorf("%s refused (ACP code %d)", method, f.Error.Code)
		}
		if len(f.Result) == 0 || json.Unmarshal(f.Result, result) != nil {
			return errWire
		}
		return nil
	}
	return errWire
}

func (c *rpc) incoming(f frame) error {
	if len(f.ID) == 0 {
		return nil
	} // Notifications, including dialogue, are never retained.
	reply := object{"jsonrpc": "2.0", "id": f.ID}
	if f.Method == "session/request_permission" {
		reply["result"] = object{"outcome": object{"outcome": "cancelled"}}
	} else {
		reply["error"] = object{"code": -32601, "message": "Unsupported client method"}
	}
	if c.in.Encode(reply) != nil {
		return errWire
	}
	return nil
}

type selectValue struct {
	Value   string `json:"value"`
	Options []struct {
		Value string `json:"value"`
	} `json:"options"`
}
type option struct {
	ID      string        `json:"id"`
	Type    string        `json:"type"`
	Current string        `json:"currentValue"`
	Options []selectValue `json:"options"`
}
type session struct {
	ID      string   `json:"sessionId"`
	Options []option `json:"configOptions"`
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
func (s session) matches(want Level, selected bool) bool {
	for _, o := range s.Options {
		if o.ID == want.ID && o.Type == "select" && o.offers(want.Value) {
			return !selected || o.Current == want.Value
		}
	}
	return false
}
func (c *rpc) configure(s session, p Profile) error {
	desired := []Level{{ID: "model", Value: p.Model}}
	if p.Level != nil {
		desired = append(desired, *p.Level)
	}
	for i, want := range desired {
		if !s.matches(want, false) {
			return fmt.Errorf("configured %s value is unavailable", want.ID)
		}
		var updated session
		if err := c.call("session/set_config_option", object{"sessionId": s.ID, "configId": want.ID, "value": want.Value}, &updated); err != nil {
			return err
		}
		s.Options = updated.Options
		for _, previous := range desired[:i+1] {
			if !s.matches(previous, true) {
				return fmt.Errorf("adapter did not confirm configured %s", previous.ID)
			}
		}
	}
	return nil
}

type Turn struct {
	Profile                                         Profile
	Workspace, Endpoint, Artelctl, CredentialFile   string
	RequestID, Participant, PreviousSession, Prompt string
	BeforePrompt                                    func(sessionID string) error
}

func (t Turn) environment() []string {
	env := []string{"HOME=" + t.Profile.Home, "PATH=" + filepath.Dir(t.Artelctl) + ":/usr/local/bin:/usr/bin:/bin",
		"ARTEL_ACP_CLI=" + t.Artelctl, "ARTEL_ACP_ENDPOINT=" + t.Endpoint, "ARTEL_ACP_REQUEST=" + t.RequestID,
		"ARTEL_ACP_PARTICIPANT=" + t.Participant, "ARTEL_REQUEST_CREDENTIAL_FILE=" + t.CredentialFile}
	if t.Profile.CodexPath != "" {
		env = append(env, "CODEX_PATH="+t.Profile.CodexPath)
	}
	return env
}

func (c *rpc) run(t Turn) error {
	var init struct {
		Version      int `json:"protocolVersion"`
		Capabilities struct {
			Load bool `json:"loadSession"`
		} `json:"agentCapabilities"`
	}
	if err := c.call("initialize", object{"protocolVersion": 1, "clientCapabilities": object{}, "clientInfo": object{"name": "arteld", "version": "1"}}, &init); err != nil {
		return err
	}
	if init.Version != 1 {
		return errors.New("adapter did not negotiate ACP v1")
	}
	s, err := c.session(t, init.Capabilities.Load)
	if err != nil {
		return err
	}
	if err = c.configure(s, t.Profile); err != nil {
		return err
	}
	if err = t.BeforePrompt(s.ID); err != nil {
		return err
	}
	var response struct {
		Stop string `json:"stopReason"`
	}
	err = c.call("session/prompt", object{"sessionId": s.ID, "prompt": []object{{"type": "text", "text": t.Prompt}}}, &response)
	if err == nil && response.Stop != "end_turn" {
		return errors.New("ACP turn interrupted")
	}
	return err
}
func (c *rpc) session(t Turn, load bool) (session, error) {
	params := object{"cwd": t.Workspace, "mcpServers": []object{}}
	var s session
	if load && t.PreviousSession != "" {
		params["sessionId"] = t.PreviousSession
		if c.call("session/load", params, &s) == nil && len(s.Options) > 0 {
			s.ID = t.PreviousSession
			return s, nil
		}
		delete(params, "sessionId")
		s = session{}
	}
	if err := c.call("session/new", params, &s); err != nil {
		return s, err
	}
	if s.ID == "" || len(s.ID) > 1024 {
		return s, errors.New("adapter returned invalid session")
	}
	return s, nil
}

// Run executes one bounded turn. A new process lets waiting assignments
// release their compute slot. Adapters supporting loadSession can reattach
// to their prior session. Other adapters get the same durable Artel context.
func Run(ctx context.Context, t Turn) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("ACP deadline required")
	}
	workspace, err := filepath.EvalSymlinks(t.Workspace)
	if err != nil || workspace != t.Workspace {
		return errors.New("registered project workspace unavailable or changed")
	}
	info, err := os.Stat(t.Profile.Home)
	if err != nil || !info.IsDir() {
		return errors.New("configured profile home unavailable")
	}
	// #nosec G204 -- The owner explicitly configures an absolute local adapter and argv in a private file.
	cmd := exec.CommandContext(ctx, t.Profile.Command[0], t.Profile.Command[1:]...)
	cmd.Dir = t.Workspace
	cmd.Env = t.environment()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.WaitDelay = time.Second
	in, err := cmd.StdinPipe()
	if err != nil {
		return errWire
	}
	defer func() { _ = in.Close() }()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return errWire
	}
	defer func() { _ = out.Close() }()
	cmd.Stderr = io.Discard
	terminate := func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Cancel = terminate
	if err = cmd.Start(); err != nil {
		return errors.New("configured ACP command unavailable")
	}
	// Close the reader even if a detached descendant inherited stdout.
	stop := context.AfterFunc(ctx, func() { _ = out.Close(); _ = in.Close() })
	defer stop()
	defer func() { _ = terminate(); _ = cmd.Wait() }()
	c := rpc{in: json.NewEncoder(in), out: bufio.NewScanner(out)}
	c.out.Buffer(make([]byte, 8192), 4<<20)
	return c.run(t)
}
