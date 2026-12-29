package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

const (
	artelHTTPTimeout      = 15 * time.Second
	artelSmokeHTTPTimeout = 65 * time.Second
	artelMaxRespBytes     = 4 << 20
	artelGitTimeout       = 5 * time.Second
	daemonStartTimeout    = 10 * time.Second
)

type daemonProbeState int

const (
	daemonReady daemonProbeState = iota
	daemonStopped
	daemonAuthError
	daemonUnavailable
)

type apiErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type apiHTTPStatusError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiHTTPStatusError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("HTTP %d (%s): %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

type artelClient struct {
	conn  local.DaemonConnection
	http  *http.Client
	token string
}

func (c *artelClient) close() {
	if c != nil && c.http != nil {
		c.http.CloseIdleConnections()
	}
}

func isConnRefused(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var netErr *net.OpError
	return errors.As(err, &netErr) && errors.Is(netErr.Err, syscall.ECONNREFUSED)
}

func isTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// probeDaemon verifies whether arteld is running and accepting owner auth.
// It returns daemonStopped ONLY when local discovery is absent or loopback
// returns ECONNREFUSED — NEVER on HTTP 401/403, timeout, or database mismatch.
func probeDaemon(ctx context.Context, endpoint, tokenFile string) (*artelClient, daemonProbeState, error) {
	paths, err := local.Resolve("", tokenFile)
	if err != nil {
		return nil, daemonUnavailable, errors.New("локальные пути artel недоступны")
	}
	conn, err := discoverArtelDaemon(endpoint)
	if err != nil {
		if errors.Is(err, local.ErrDaemonDiscoveryNotFound) {
			return nil, daemonStopped, err
		}
		return nil, daemonUnavailable, err
	}
	token, tokErr := local.ReadToken(paths.TokenFile)
	if tokErr != nil {
		return nil, daemonAuthError, errors.New("файл токена владельца недоступен или небезопасен")
	}
	client := &artelClient{
		conn:  conn,
		http:  conn.HTTPClient(artelSmokeHTTPTimeout),
		token: token,
	}
	var health map[string]any
	if err := client.getJSON(ctx, "/healthz", &health); err != nil {
		client.close()
		if isTimeoutErr(err) {
			return nil, daemonUnavailable, fmt.Errorf("arteld не отвечает (таймаут): %w", err)
		}
		if isConnRefused(err) {
			return nil, daemonStopped, err
		}
		return nil, daemonUnavailable, err
	}
	var projList struct {
		Items []app.ProjectSummary `json:"items"`
	}
	if err := client.getJSON(ctx, "/v1/projects", &projList); err != nil {
		client.close()
		var stErr *apiHTTPStatusError
		if errors.As(err, &stErr) && (stErr.Status == http.StatusUnauthorized || stErr.Status == http.StatusForbidden) {
			return nil, daemonAuthError, fmt.Errorf("ошибка авторизации arteld (HTTP %d): проверьте --token-file", stErr.Status)
		}
		if isTimeoutErr(err) {
			return nil, daemonUnavailable, fmt.Errorf("arteld не отвечает (таймаут): %w", err)
		}
		if isConnRefused(err) {
			return nil, daemonStopped, err
		}
		return nil, daemonUnavailable, err
	}
	return client, daemonReady, nil
}

func (c *artelClient) doJSON(ctx context.Context, method, path, idempotencyKey string, reqBody, out any) error {
	return c.doJSONWithTimeout(ctx, artelHTTPTimeout, method, path, idempotencyKey, reqBody, out)
}

func (c *artelClient) doJSONWithTimeout(ctx context.Context, timeout time.Duration, method, path, idempotencyKey string, reqBody, out any) error {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	// #nosec G704 -- Endpoint is validated as numeric IPv4 loopback with pinned daemon TLS discovery.
	req, err := http.NewRequestWithContext(reqCtx, method, c.conn.Endpoint()+path, bodyReader)
	if err != nil {
		return err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	// #nosec G704 -- Endpoint is validated as numeric IPv4 loopback with pinned daemon TLS discovery.
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, artelMaxRespBytes+1))
	if err != nil {
		return err
	}
	if len(data) > artelMaxRespBytes {
		return errors.New("ответ arteld превысил допустимый размер 4 MiB")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var eb apiErrorBody
		_ = json.Unmarshal(data, &eb)
		return &apiHTTPStatusError{Status: resp.StatusCode, Code: eb.Code, Message: eb.Message}
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("некорректный JSON-ответ arteld: %w", err)
		}
	}
	return nil
}

func (c *artelClient) getJSON(ctx context.Context, path string, out any) error {
	return c.doJSON(ctx, http.MethodGet, path, "", nil, out)
}

func (c *artelClient) postJSON(ctx context.Context, path, idempotencyKey string, reqBody, out any) error {
	return c.doJSON(ctx, http.MethodPost, path, idempotencyKey, reqBody, out)
}

func (c *artelClient) postJSONWithTimeout(ctx context.Context, timeout time.Duration, path, idempotencyKey string, reqBody, out any) error {
	return c.doJSONWithTimeout(ctx, timeout, http.MethodPost, path, idempotencyKey, reqBody, out)
}

func (c *artelClient) listProjects(ctx context.Context) ([]app.ProjectSummary, error) {
	var resp struct {
		Items []app.ProjectSummary `json:"items"`
	}
	if err := c.getJSON(ctx, "/v1/projects", &resp); err != nil {
		return nil, err
	}
	return resp.Items, nil
}

func isCanonicalUUID(raw string) bool {
	if raw == "" {
		return false
	}
	parsed, err := uuid.Parse(raw)
	return err == nil && parsed.String() == raw
}

func isCardRef(ref domain.RequestNumberLookup) bool {
	return ref.Kind == domain.RequestNumberKindCard || ref.CardID != ""
}

func parentRequestCLIArg(ref domain.RequestNumberLookup) string {
	if ref.RequestShortID > 0 {
		return strconv.FormatInt(ref.RequestShortID, 10)
	}
	return ref.RequestID
}

func formatParentRequestLabel(ref domain.RequestNumberLookup) string {
	if ref.RequestShortID > 0 {
		return fmt.Sprintf("#%d", ref.RequestShortID)
	}
	return ref.RequestID
}

// resolveRequestRef resolves a positive #N / N short_id (request or card) or
// canonical request UUID via arteld, validating lookup consistency before any
// caller can issue mutating requests.
func (c *artelClient) resolveRequestRef(ctx context.Context, raw string) (domain.RequestNumberLookup, error) {
	trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "#"))
	if trimmed == "" {
		return domain.RequestNumberLookup{}, errors.New("требуется номер задачи #N или UUID")
	}
	if isCanonicalUUID(trimmed) {
		var req domain.Request
		if err := c.getJSON(ctx, "/acp/v1/requests/"+trimmed, &req); err != nil {
			return domain.RequestNumberLookup{}, err
		}
		return domain.RequestNumberLookup{
			ShortID:        req.ShortID,
			Kind:           domain.RequestNumberKindRequest,
			RequestID:      req.ID,
			RequestShortID: req.ShortID,
			ProjectID:      req.ProjectID,
			State:          req.State,
		}, nil
	}
	n, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != trimmed {
		return domain.RequestNumberLookup{}, fmt.Errorf("некорректный идентификатор задачи %q (ожидается положительное число #N или UUID)", raw)
	}
	var out domain.RequestNumberLookup
	if err := c.getJSON(ctx, "/v1/requests/by-number/"+trimmed, &out); err != nil {
		return domain.RequestNumberLookup{}, err
	}
	return validateResolvedNumberLookup(n, out)
}

func validateResolvedNumberLookup(n int64, out domain.RequestNumberLookup) (domain.RequestNumberLookup, error) {
	if out.ShortID != n || !isCanonicalUUID(out.RequestID) || !isCanonicalUUID(out.ProjectID) || strings.TrimSpace(out.State) == "" {
		return domain.RequestNumberLookup{}, fmt.Errorf("некорректный ответ arteld при разрешении #%d", n)
	}
	switch out.Kind {
	case domain.RequestNumberKindCard:
		if !isCanonicalUUID(out.CardID) || out.RequestShortID <= 0 || out.RequestShortID == out.ShortID {
			return domain.RequestNumberLookup{}, fmt.Errorf("неполный или противоречивый ответ arteld для карточки #%d", n)
		}
	case "", domain.RequestNumberKindRequest:
		if out.CardID != "" || out.CardTitle != "" || out.CardStage != "" {
			return domain.RequestNumberLookup{}, fmt.Errorf("противоречивый ответ arteld для #%d: карточные поля без kind=card", n)
		}
		if out.RequestShortID != 0 && out.RequestShortID != out.ShortID {
			return domain.RequestNumberLookup{}, fmt.Errorf("противоречивый ответ arteld для #%d: request_short_id=%d не совпадает с short_id", n, out.RequestShortID)
		}
		out.Kind = domain.RequestNumberKindRequest
		out.RequestShortID = out.ShortID
	default:
		return domain.RequestNumberLookup{}, fmt.Errorf("неизвестный тип объекта %q для #%d", out.Kind, n)
	}
	return out, nil
}

type localGitInfo struct {
	root         string
	commonDir    string
	head         string
	objectFormat string
}

func runTrustedGit(ctx context.Context, dir string, gitArgs ...string) (string, error) {
	out, _, err := runReadOnlyGitNoLock(ctx, dir, gitArgs...)
	if err != nil {
		return "", err
	}
	// Strip only the trailing line terminator so directory names ending in spaces stay intact.
	out = strings.TrimSuffix(out, "\n")
	out = strings.TrimSuffix(out, "\r")
	return out, nil
}

func inspectLocalGitRepo(ctx context.Context, dir string) (localGitInfo, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return localGitInfo{}, err
	}
	root, err := runTrustedGit(ctx, absDir, "rev-parse", "--show-toplevel")
	if err != nil || root == "" {
		return localGitInfo{}, errors.New("текущий каталог не является Git-репозиторием")
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	commonDir, err := runTrustedGit(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || commonDir == "" {
		return localGitInfo{}, errors.New("не удалось определить git-common-dir репозитория")
	}
	if resolved, err := filepath.EvalSymlinks(commonDir); err == nil {
		commonDir = resolved
	}
	head, err := runTrustedGit(ctx, root, "rev-parse", "--verify", "HEAD")
	if err != nil || !isHexRevision(head) {
		return localGitInfo{}, errors.New("в репозитории нет коммита HEAD (сделайте первый коммит перед запуском)")
	}
	objFmt, err := runTrustedGit(ctx, root, "rev-parse", "--show-object-format")
	if err != nil || (objFmt != "sha1" && objFmt != "sha256") {
		objFmt = "sha1"
	}
	return localGitInfo{
		root:         filepath.Clean(root),
		commonDir:    filepath.Clean(commonDir),
		head:         head,
		objectFormat: objFmt,
	}, nil
}

func isHexRevision(s string) bool {
	if len(s) != 40 && len(s) != 64 {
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

func canonicalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

func findProjectByRoot(projects []app.ProjectSummary, repoRoot string) (app.ProjectSummary, bool) {
	want := canonicalPath(repoRoot)
	for _, p := range projects {
		if p.Archived {
			continue
		}
		if canonicalPath(p.RootPath) == want {
			return p, true
		}
	}
	return app.ProjectSummary{}, false
}
