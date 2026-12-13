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
	"github.com/lllypuk/artel/internal/store"
)

const (
	defaultCodexBinary  = "codex"
	defaultCodexTimeout = 15 * time.Second
	maxCapturedOutBytes = 64 * 1024
	maxFailureLineBytes = 256
)

const uuidPattern = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`

var (
	sessionBusyPattern        = regexp.MustCompile(`^(?:(?:error|codex queue): )?(?:thread|session)(?: (` + uuidPattern + `))?(?: is)? (?:busy|locked|currently running|in use)\.?$|^queue rejected: session busy\.?$`)
	sessionClosedPattern      = regexp.MustCompile(`^(?:(?:error|codex queue): )?(?:thread|session)(?: (` + uuidPattern + `))?(?: is)? (?:closed|archived|ended|stopped)\.?$`)
	sessionUnavailablePattern = regexp.MustCompile(`^(?:(?:error|codex queue): )?(?:(?:thread|session)(?: (` + uuidPattern + `))?(?: is)? (?:not found|unknown|unavailable|does not exist|not running)|no (?:matching |such )?(?:thread|session)(?: found)?)\.?$`)
	temporaryErrorPattern     = regexp.MustCompile(`^(?:(?:error|codex queue): )?(?:(?:local )?(?:codex )?(?:daemon|app[- ]server)(?: is)? (?:not running|unavailable|unreachable)|failed to connect to (?:the )?(?:local )?(?:codex )?(?:daemon|app[- ]server|socket): connection refused|connection refused(?: to (?:the )?(?:local )?(?:codex )?(?:daemon|app[- ]server|socket))?)\.?$`)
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

// Sender dispatches a single formatted notify-only message to a concrete session UUID.
type Sender interface {
	Send(ctx context.Context, sessionID, message string) SendResult
}

// CodexSender invokes `codex queue --thread <UUID> --message <TEXT>` locally
// without shell interpolation, without `--resume`, and without Artel secrets.
type CodexSender struct {
	Binary  string
	Timeout time.Duration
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

func sanitizeCodexEnv(environ []string) []string {
	clean := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, _, found := strings.Cut(entry, "=")
		if !found {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(key), "ARTEL_") {
			continue
		}
		clean = append(clean, entry)
	}
	return clean
}

// Send executes local `codex queue` once for sessionID and classifies the result
// conservatively so exit 0 means queued (never confirmed) and uncertain failures
// resolve to unknown without blind retries.
func (s CodexSender) Send(ctx context.Context, sessionID, message string) SendResult {
	if !isCanonicalUUID(sessionID) || strings.TrimSpace(message) == "" || strings.ContainsRune(message, 0) {
		return SendResult{
			Outcome:       domain.NotificationAttemptRetryableFailure,
			FailureReason: domain.NotificationFailureSessionUnavailable,
		}
	}
	binary := strings.TrimSpace(s.Binary)
	if binary == "" {
		binary = defaultCodexBinary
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
	return s.execCodexQueue(ctx, resolved, sessionID, message)
}

func (s CodexSender) execCodexQueue(ctx context.Context, resolved, sessionID, message string) SendResult {
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = defaultCodexTimeout
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var stdout, stderr limitedBuffer
	// #nosec G204 -- Direct local executable lookup with validated UUID sessionID and message arg; no shell and no --resume.
	cmd := exec.CommandContext(cmdCtx, resolved, "queue", "--thread", sessionID, "--message", message)
	cmd.Env = sanitizeCodexEnv(os.Environ())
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
	return classifyCodexWaitError(ctx, cmdCtx, sessionID, err, &stdout, &stderr)
}

func classifyCodexWaitError(parentCtx, cmdCtx context.Context, sessionID string, err error, stdout, stderr *limitedBuffer) SendResult {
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
	return classifyCodexExitError(sessionID, stdout, stderr)
}

func matchSessionPattern(re *regexp.Regexp, line, sessionID string) bool {
	m := re.FindStringSubmatch(line)
	return m != nil && (len(m) < 2 || m[1] == "" || m[1] == sessionID)
}

func classifyCodexExitError(sessionID string, stdout, stderr *limitedBuffer) SendResult {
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
	case matchSessionPattern(sessionBusyPattern, line, sessionID):
		return SendResult{Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionBusy}
	case matchSessionPattern(sessionClosedPattern, line, sessionID):
		return SendResult{Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionClosed}
	case matchSessionPattern(sessionUnavailablePattern, line, sessionID):
		return SendResult{Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionUnavailable}
	case temporaryErrorPattern.MatchString(line):
		return SendResult{Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureTemporaryError}
	default:
		return SendResult{Outcome: domain.NotificationAttemptUnknown, UnknownReason: domain.NotificationUnknownAmbiguousExit}
	}
}
