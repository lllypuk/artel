package notifications

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const (
	defaultAgtermBinary  = "agtermctl"
	defaultAgtermTitle   = "Artel"
	defaultNotifyTimeout = 15 * time.Second
	maxCapturedOutBytes  = 64 * 1024
	maxFailureLineBytes  = 256
)

const uuidPattern = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`

var allowedAgtermEnvKeys = map[string]struct{}{
	"PATH":            {},
	"HOME":            {},
	"XDG_DATA_HOME":   {},
	"XDG_RUNTIME_DIR": {},
	"TMPDIR":          {},
	"USER":            {},
	"LOGNAME":         {},
	"LANG":            {},
	"LC_ALL":          {},
	"LC_CTYPE":        {},
}

var (
	agtermSessionBusyPattern = regexp.MustCompile(
		`^(?:(?:error|agtermctl(?: notify)?): )?(?:session|target)(?: (` + uuidPattern + `))?(?: is)? (?:busy|locked|in use)\.?$`,
	)
	agtermSessionClosedPattern = regexp.MustCompile(
		`^(?:(?:error|agtermctl(?: notify)?): )?(?:session|target)(?: (` + uuidPattern + `))?(?: is)? (?:closed|ended|gone)\.?$`,
	)
	agtermSessionUnavailablePattern = regexp.MustCompile(
		`^(?:(?:error|agtermctl(?: notify)?): )?(?:(?:session|target)(?: (` + uuidPattern + `))?(?: is)? (?:not found|notfound|unknown|unavailable|does not exist)|no (?:matching |such )?(?:session|target)(?: found|: (` + uuidPattern + `))?|notfound(?:: (?:session|target)(?: (` + uuidPattern + `))?)?)\.?$`,
	)
	agtermTemporaryErrorPattern = regexp.MustCompile(
		`^(?:(?:error|agtermctl(?: notify)?): )?(?:connect\([^()\r\n]+\) failed: (?:no such file or directory|connection refused)(?: (?:\x{2014}|--?) agterm may be stopped or unable to accept connections)?|(?:local )?agterm(?: (?:app|daemon|socket|control socket))?(?: is)? (?:not running|unavailable|unreachable)|failed to connect to (?:the )?(?:local )?agterm(?: (?:app|daemon|socket|control socket))?: (?:connection refused|no such file or directory)|connection refused(?: to (?:the )?(?:local )?agterm(?: (?:app|daemon|socket|control socket))?)?)\.?$`,
	)
)

// SendResult describes the strictly classified outcome of one external delivery call.
type SendResult struct {
	Outcome       string
	FailureReason string
	UnknownReason string
}

// AttemptInput converts r into the API request body for recording an attempt outcome.
func (r SendResult) AttemptInput() store.RecordNotificationAttemptInput {
	return store.RecordNotificationAttemptInput{
		Outcome:       r.Outcome,
		FailureReason: r.FailureReason,
		UnknownReason: r.UnknownReason,
	}
}

// Sender dispatches a single opaque notify-only signal to a concrete session UUID
// for a specific external notification client adapter.
type Sender interface {
	Client() string
	Send(ctx context.Context, sessionID, signal string) SendResult
}

// AgtermSender invokes passive `<Binary> notify <signal> --title Artel --target <UUID> [--socket <SOCKET>]`
// directly without shell interpolation, without window selection, without sensitive prose,
// and with a minimal environment allowlist.
type AgtermSender struct {
	Binary  string
	Socket  string
	Timeout time.Duration
}

// Client reports the external client identifier handled by AgtermSender.
func (AgtermSender) Client() string {
	return domain.NotificationClientAgterm
}

type limitedBuffer struct {
	buf       bytes.Buffer
	truncated bool
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	rem := maxCapturedOutBytes - w.buf.Len()
	if rem > 0 {
		take := min(len(p), rem)
		_, _ = w.buf.Write(p[:take])
		if take < len(p) {
			w.truncated = true
		}
	} else if len(p) > 0 {
		w.truncated = true
	}
	return len(p), nil
}

func buildAgtermEnv(environ []string) []string {
	clean := make([]string, 0, len(allowedAgtermEnvKeys))
	for _, entry := range environ {
		key, _, found := strings.Cut(entry, "=")
		if !found {
			continue
		}
		if _, allowed := allowedAgtermEnvKeys[key]; !allowed {
			continue
		}
		clean = append(clean, entry)
	}
	return clean
}

func validAgtermSocketPath(socket string) (string, bool) {
	trimmed := strings.TrimSpace(socket)
	if trimmed == "" {
		return "", true
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", false
	}
	for i := range len(trimmed) {
		if trimmed[i] < 0x20 || trimmed[i] == 0x7f {
			return "", false
		}
	}
	if local.CheckNoSymlinks(trimmed) != nil {
		return "", false
	}
	return trimmed, true
}

// Send executes local `agtermctl notify` once for canonical sessionID and classifies the
// outcome conservatively so exit 0 means queued (never confirmed) and uncertain
// failures resolve to unknown without blind retries.
func (s AgtermSender) Send(ctx context.Context, sessionID, signal string) SendResult {
	canonicalSessionID, ok := domain.NormalizeNotificationSessionID(sessionID)
	if !ok || !IsOpaqueNotificationSignal(signal) {
		return SendResult{
			Outcome:       domain.NotificationAttemptRetryableFailure,
			FailureReason: domain.NotificationFailureSessionUnavailable,
		}
	}
	socket, ok := validAgtermSocketPath(s.Socket)
	if !ok {
		return SendResult{
			Outcome:       domain.NotificationAttemptRetryableFailure,
			FailureReason: domain.NotificationFailureClientUnavailable,
		}
	}
	binary := strings.TrimSpace(s.Binary)
	if binary == "" {
		binary = defaultAgtermBinary
	}
	if strings.ContainsRune(binary, 0) {
		return SendResult{
			Outcome:       domain.NotificationAttemptRetryableFailure,
			FailureReason: domain.NotificationFailureClientUnavailable,
		}
	}
	resolved, err := exec.LookPath(binary)
	if err != nil {
		return SendResult{
			Outcome:       domain.NotificationAttemptRetryableFailure,
			FailureReason: domain.NotificationFailureClientUnavailable,
		}
	}
	if ctx.Err() != nil {
		return SendResult{
			Outcome:       domain.NotificationAttemptRetryableFailure,
			FailureReason: domain.NotificationFailureTemporaryError,
		}
	}
	return s.execAgtermNotify(ctx, resolved, canonicalSessionID, signal, socket)
}

func (s AgtermSender) execAgtermNotify(ctx context.Context, resolved, sessionID, signal, socket string) SendResult {
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = defaultNotifyTimeout
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{"notify", signal, "--title", defaultAgtermTitle, "--target", sessionID}
	if socket != "" {
		args = append(args, "--socket", socket)
	}

	var stdout, stderr limitedBuffer
	// #nosec G204 -- Direct local agtermctl invocation with canonical UUID target, opaque signal, and validated socket; no shell.
	cmd := exec.CommandContext(cmdCtx, resolved, args...)
	cmd.Env = buildAgtermEnv(os.Environ())
	cmd.Stdin = nil
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second

	if err := cmd.Start(); err != nil {
		return SendResult{
			Outcome:       domain.NotificationAttemptRetryableFailure,
			FailureReason: domain.NotificationFailureClientUnavailable,
		}
	}
	err := cmd.Wait()
	if err == nil {
		return SendResult{Outcome: domain.NotificationAttemptQueued}
	}
	return classifyAgtermWaitError(ctx, cmdCtx, sessionID, err, &stdout, &stderr)
}

func classifyAgtermWaitError(parentCtx, cmdCtx context.Context, sessionID string, err error, stdout, stderr *limitedBuffer) SendResult {
	if errors.Is(parentCtx.Err(), context.Canceled) {
		return SendResult{
			Outcome:       domain.NotificationAttemptUnknown,
			UnknownReason: domain.NotificationUnknownInterrupted,
		}
	}
	if errors.Is(cmdCtx.Err(), context.DeadlineExceeded) {
		return SendResult{
			Outcome:       domain.NotificationAttemptUnknown,
			UnknownReason: domain.NotificationUnknownTimeout,
		}
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return SendResult{
			Outcome:       domain.NotificationAttemptUnknown,
			UnknownReason: domain.NotificationUnknownAmbiguousExit,
		}
	}
	if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return SendResult{
			Outcome:       domain.NotificationAttemptUnknown,
			UnknownReason: domain.NotificationUnknownAmbiguousExit,
		}
	}
	return classifyAgtermExitError(sessionID, stdout, stderr)
}

func matchSessionPattern(re *regexp.Regexp, line, sessionID string) bool {
	m := re.FindStringSubmatch(line)
	if m == nil {
		return false
	}
	for _, capID := range m[1:] {
		if capID != "" && capID != sessionID {
			return false
		}
	}
	return true
}

func classifyAgtermExitError(sessionID string, stdout, stderr *limitedBuffer) SendResult {
	if stdout.truncated || stderr.truncated || strings.TrimSpace(stdout.buf.String()) != "" {
		return SendResult{
			Outcome:       domain.NotificationAttemptUnknown,
			UnknownReason: domain.NotificationUnknownAmbiguousExit,
		}
	}
	trimmed := strings.TrimSpace(stderr.buf.String())
	if trimmed == "" || len(trimmed) > maxFailureLineBytes || strings.ContainsAny(trimmed, "\r\n") {
		return SendResult{
			Outcome:       domain.NotificationAttemptUnknown,
			UnknownReason: domain.NotificationUnknownAmbiguousExit,
		}
	}
	line := strings.ToLower(trimmed)
	switch {
	case matchSessionPattern(agtermSessionBusyPattern, line, sessionID):
		return SendResult{Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionBusy}
	case matchSessionPattern(agtermSessionClosedPattern, line, sessionID):
		return SendResult{Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionClosed}
	case matchSessionPattern(agtermSessionUnavailablePattern, line, sessionID):
		return SendResult{Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionUnavailable}
	case agtermTemporaryErrorPattern.MatchString(line):
		return SendResult{Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureTemporaryError}
	default:
		return SendResult{Outcome: domain.NotificationAttemptUnknown, UnknownReason: domain.NotificationUnknownAmbiguousExit}
	}
}
