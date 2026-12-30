package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const (
	defaultProjectSmokeTimeout = 45 * time.Second
	smokeMCPProbeMarker        = "artel_mcp_smoke_probe_v1"
	smokeMCPAckMarker          = "artel_mcp_smoke_ack_v1"
	smokeMCPPingTool           = "artel_smoke_ping"
)

// ProjectSmokeService executes strictly opt-in, owner-authorized live ACP
// adapter smoke checks in a disposable private directory outside any project
// repository. Read-only init, readiness, and preflight never call this service.
type ProjectSmokeService struct {
	store       *store.Store
	runtime     *ACPRuntime
	cleanupLock *os.File
	timeout     time.Duration
	runTurn     func(ctx context.Context, t acp.Turn) (acp.TurnObservation, error)
}

// NewProjectSmokeService constructs a live adapter smoke service.
func NewProjectSmokeService(s *store.Store, rt *ACPRuntime, cleanupLock *os.File) *ProjectSmokeService {
	return &ProjectSmokeService{
		store:       s,
		runtime:     rt,
		cleanupLock: cleanupLock,
		timeout:     defaultProjectSmokeTimeout,
		runTurn:     acp.Run,
	}
}

// WithTimeout overrides the bounded per-smoke execution timeout (primarily for
// deterministic tests).
func (s *ProjectSmokeService) WithTimeout(d time.Duration) *ProjectSmokeService {
	if d > 0 {
		s.timeout = d
	}
	return s
}

type smokeMCPProbeFile struct {
	Marker  string `json:"marker"`
	Nonce   string `json:"nonce"`
	AckFile string `json:"ack_file"`
}

type smokeMCPAckFile struct {
	Marker string `json:"marker"`
	Nonce  string `json:"nonce"`
}

type resolvedSmokeTarget struct {
	artelctl        string
	profile         acp.Profile
	profileName     string
	profileVersion  string
	transport       string
	transportSource string
	bound           bool
	repoRoots       []string
	repoRootsErr    error
	dataDir         string
	tokenFile       string
	forbiddenRoots  []string
}

// Run performs an opt-in live adapter smoke check for (projectID, role),
// checking completed replays before live config lookup and atomically
// reserving the owner idempotency key in SQLite BEFORE spawning any adapter
// process so concurrent POSTs, lost responses, and daemon restarts never launch
// duplicate paid turns.
func (s *ProjectSmokeService) Run(ctx context.Context, key, projectID, role string) (store.Result, error) {
	return s.RunWithExpectedBindingVersion(ctx, key, projectID, role, 0)
}

// RunWithExpectedBindingVersion executes Run while optionally requiring that
// the project's durable ACP binding version still matches expectedBindingVersion
// under WithDeliveryPolicyLock before reserving or launching a fresh smoke turn.
// Completed receipts for key still replay unconditionally.
func (s *ProjectSmokeService) RunWithExpectedBindingVersion(ctx context.Context, key, projectID, role string, expectedBindingVersion int64) (store.Result, error) {
	if role == "" {
		role = "developer"
	}
	if role != "developer" && role != "coordinator" {
		return store.Result{}, domain.Invalid("role must be developer or coordinator")
	}
	if expectedBindingVersion < 0 {
		return store.Result{}, domain.Invalid("expected_binding_version must be a positive integer")
	}
	// Early read-only replay lookup so completed reports still replay cleanly
	// even if ACP configuration is later disabled or modified.
	if existing, found, err := s.store.LookupProjectSmokeRun(ctx, key, projectID, role); err != nil {
		return store.Result{}, err
	} else if found && existing.Replay != nil {
		return *existing.Replay, nil
	}
	var (
		target      resolvedSmokeTarget
		reservation store.SmokeReservation
	)
	// Serialize smoke target resolution + SQLite reservation against concurrent
	// live binding updates so smoke never launches an obsolete profile after a
	// binding update commits, and release the lock before spawning the adapter.
	if lockErr := s.store.WithDeliveryPolicyLock(ctx, projectID, func() error {
		if existing, found, err := s.store.LookupProjectSmokeRun(ctx, key, projectID, role); err != nil {
			return err
		} else if found && existing.Replay != nil {
			reservation = existing
			return nil
		}
		var rErr error
		target, rErr = s.resolveTarget(ctx, projectID, role, expectedBindingVersion)
		if rErr != nil {
			return rErr
		}
		reservation, rErr = s.store.ReserveProjectSmokeRun(ctx, key, projectID, role)
		return rErr
	}); lockErr != nil {
		return store.Result{}, MapWorkspaceAPIError(lockErr)
	}
	if reservation.Replay != nil {
		return *reservation.Replay, nil
	}

	report, cleanupPending := s.executeSmokeTurn(ctx, projectID, role, target)
	if cleanupPending {
		// Keep the in_progress reservation and disposable workspace until
		// daemon startup reconciliation acquires the cleanup lock.
		return store.Result{}, domain.Conflict("smoke adapter cleanup is still pending; restart arteld to clear the smoke reservation")
	}
	body, mErr := json.Marshal(report)
	if mErr != nil {
		_ = s.store.MarkProjectSmokeRunUnknown(context.WithoutCancel(ctx), key)
		return store.Result{}, mErr
	}
	if cErr := s.store.CompleteProjectSmokeRun(context.WithoutCancel(ctx), key, http.StatusOK, body); cErr != nil {
		_ = s.store.MarkProjectSmokeRunUnknown(context.WithoutCancel(ctx), key)
		return store.Result{}, cErr
	}
	return store.Result{Status: http.StatusOK, Body: body}, nil
}

func (s *ProjectSmokeService) ensureSmokeRuntimeSynchronized(ctx context.Context, projectID string, expectedBindingVersion int64) (*ACPRuntimeSnapshot, error) {
	snap := s.runtime.Snapshot()
	if snap == nil || !snap.ACPLoaded {
		return nil, domain.Conflict("ACP configuration is not loaded on this daemon")
	}
	dbBinding, hasDBBinding, bErr := s.store.ProjectACPBinding(ctx, projectID)
	if bErr != nil {
		return nil, bErr
	}
	if expectedBindingVersion > 0 && (!hasDBBinding || dbBinding.Version != expectedBindingVersion) {
		return nil, domain.Conflict("project ACP binding version changed since inspection; refresh readiness and retry smoke")
	}
	if !hasDBBinding {
		return snap, nil
	}
	if snapBinding, hasSnap := snap.Resolved.BoundProjects[projectID]; hasSnap && snapBinding.Version == dbBinding.Version {
		return snap, nil
	}
	refreshed, rErr := s.runtime.RefreshAfterCommit(ctx, DefaultPostCommitRefreshTimeout)
	if rErr != nil {
		return nil, rErr
	}
	if refreshed == nil || !refreshed.ACPLoaded {
		return nil, domain.Conflict("ACP configuration is not loaded on this daemon")
	}
	if snapBinding, hasSnap := refreshed.Resolved.BoundProjects[projectID]; hasSnap {
		if snapBinding.Version != dbBinding.Version {
			return nil, &domain.Error{Code: "daemon_unavailable", Message: "project ACP binding snapshot is not yet synchronized; retry smoke"}
		}
		return refreshed, nil
	}
	// After a fresh RefreshAfterCommit, absence from BoundProjects means the
	// project is archived or its durable binding is invalid (never a transient
	// synchronization lag); let resolveTarget return an explicit 409 conflict.
	return refreshed, nil
}

func (s *ProjectSmokeService) resolveTarget(ctx context.Context, projectID, role string, expectedBindingVersion int64) (resolvedSmokeTarget, error) {
	if s == nil || s.runtime == nil {
		return resolvedSmokeTarget{}, domain.Conflict("ACP runtime is not enabled on this daemon")
	}
	snap, err := s.ensureSmokeRuntimeSynchronized(ctx, projectID, expectedBindingVersion)
	if err != nil {
		return resolvedSmokeTarget{}, err
	}
	proj, ok := snap.Resolved.Config.Projects[projectID]
	if !ok {
		if issues := snap.Resolved.BindingIssues[projectID]; len(issues) > 0 {
			return resolvedSmokeTarget{}, domain.Conflict("project ACP binding is invalid (check readiness and repair with update-binding): " + issues[0].Message)
		}
		return resolvedSmokeTarget{}, domain.Conflict("project is not bound to an active ACP configuration")
	}
	var prof acp.Profile
	var ref *domain.ProfileRef
	if role == "coordinator" {
		prof = proj.Coordinator
		ref = proj.ProfileRefs.Coordinator
	} else {
		prof = proj.Developer
		ref = proj.ProfileRefs.Developer
	}
	if len(prof.Command) == 0 || prof.Home == "" {
		return resolvedSmokeTarget{}, domain.Conflict("requested ACP role profile is not configured")
	}
	transport, transportSource := prof.EffectiveArtelTransport()
	if acp.ProfileUsesSandbox(prof.Command) && transport == acp.ArtelTransportCLI {
		return resolvedSmokeTarget{}, domain.Conflict("sandboxed profile cannot use artel_transport=cli")
	}
	repoRoots, bound, repoRootsErr := s.collectSmokeRepoRoots(ctx, snap, projectID)
	out := resolvedSmokeTarget{
		artelctl:        snap.Resolved.Config.Artelctl,
		profile:         prof,
		transport:       transport,
		transportSource: transportSource,
		bound:           bound,
		repoRoots:       repoRoots,
		repoRootsErr:    repoRootsErr,
		dataDir:         s.runtime.paths.DataDir,
		tokenFile:       s.runtime.paths.TokenFile,
		forbiddenRoots:  snap.ForbiddenRoots,
	}
	if ref != nil {
		out.profileName = ref.Name
		out.profileVersion = ref.Version
	}
	return out, nil
}

func (s *ProjectSmokeService) collectAllRegisteredProjectRoots(ctx context.Context, snap *ACPRuntimeSnapshot) []string {
	var extra []string
	if snap != nil {
		for _, r := range snap.ProjectRoots {
			if r != "" {
				extra = append(extra, r)
			}
		}
		for _, r := range snap.ProjectRepoDirs {
			if r != "" {
				extra = append(extra, r)
			}
		}
		for _, r := range snap.WorkspaceRepoDirs {
			if r != "" {
				extra = append(extra, r)
			}
		}
	}
	if state, err := s.store.Snapshot(ctx); err == nil {
		for _, p := range state.Projects {
			if p.RootPath != "" {
				extra = append(extra, p.RootPath)
			}
		}
	}
	return extra
}

func (s *ProjectSmokeService) collectSmokeRepoRoots(ctx context.Context, snap *ACPRuntimeSnapshot, projectID string) ([]string, bool, error) {
	var projectRoot, repoCommonDir string
	var bound bool
	projRow, found, projErr := s.store.Project(ctx, projectID)
	if projErr != nil {
		return nil, true, projErr
	}
	if found {
		projectRoot = projRow.RootPath
	}
	if snap != nil {
		if b, ok := snap.Resolved.BoundProjects[projectID]; ok {
			bound = true
			if b.CanonicalRoot != "" {
				projectRoot = b.CanonicalRoot
			}
			repoCommonDir = b.RepoCommonDir
		} else if rd := snap.ProjectRepoDirs[projectID]; rd != "" {
			repoCommonDir = rd
		}
	}
	var roots []string
	if projectRoot != "" || repoCommonDir != "" {
		collected, err := collectRepositoryBoundaryRoots(ctx, projectRoot, "", repoCommonDir)
		switch {
		case err == nil && len(collected) > 0:
			roots = append(roots, collected...)
		case bound:
			if err == nil {
				err = errors.New("bound project repository worktree roots could not be verified")
			}
			return nil, true, err
		default:
			roots = append(roots, repositoryBoundaryRoots(projectRoot, repoCommonDir, "")...)
		}
	}
	roots = append(roots, s.collectAllRegisteredProjectRoots(ctx, snap)...)
	return roots, bound, nil
}

func (s *ProjectSmokeService) executeSmokeTurn(ctx context.Context, projectID, role string, target resolvedSmokeTarget) (domain.ProjectSmokeReport, bool) {
	start := time.Now()
	report := domain.ProjectSmokeReport{
		ProjectID:      projectID,
		Role:           role,
		ProfileName:    target.profileName,
		ProfileVersion: target.profileVersion,
		Transport:      target.transport,
	}

	if target.bound && target.repoRootsErr != nil {
		report.Diagnosis = domain.SmokeDiagnosisConfigError
		report.Message = "bound project repository worktree roots could not be verified before smoke launch"
		report.NextAction = "Verify the bound Git repository and its linked worktrees are accessible, then retry with a new idempotency key."
		report.DurationMS = time.Since(start).Milliseconds()
		return report, false
	}
	worktreesRoot := ""
	protectedRoots := slices.Clone(target.forbiddenRoots)
	if target.dataDir != "" {
		worktreesRoot = filepath.Clean(target.dataDir) + ".worktrees"
		protectedRoots = append(protectedRoots, target.dataDir, worktreesRoot)
	}
	if target.tokenFile != "" {
		protectedRoots = append(protectedRoots, target.tokenFile)
	}
	var homeIssues []ReadinessIssue
	if !verifyRoleHomeAgainstRoots(target.profile.Home, target.dataDir, target.tokenFile, worktreesRoot, target.repoRoots, &homeIssues) {
		report.Diagnosis = domain.SmokeDiagnosisConfigError
		report.Message = firstIssueMessage(homeIssues, "profile HOME unavailable, non-canonical, or overlaps repository or daemon state")
		report.NextAction = "Fix the profile HOME directory so it is a canonical private directory outside project repositories and daemon state, then retry."
		report.DurationMS = time.Since(start).Milliseconds()
		return report, false
	}

	smokeDir, err := createPrivateSmokeTempDir(target.repoRoots, protectedRoots)
	if err != nil {
		report.Diagnosis = domain.SmokeDiagnosisConfigError
		report.Message = "cannot prepare disposable private smoke workspace outside project repositories"
		report.NextAction = "Check TMPDIR and local temp directory permissions (must be outside project repositories) and retry with a new idempotency key."
		report.DurationMS = time.Since(start).Milliseconds()
		return report, false
	}
	cleanupPending := false
	defer func() {
		if !cleanupPending {
			_ = os.RemoveAll(smokeDir)
		}
	}()

	turn, nonce, ackPath, prepErr := buildSmokeTurn(smokeDir, target, s.cleanupLock)
	if prepErr != nil {
		report.Diagnosis = domain.SmokeDiagnosisConfigError
		report.Message = "cannot prepare probe-only smoke turn configuration"
		report.NextAction = "Verify artelctl binary and profile home directory permissions, then retry."
		report.DurationMS = time.Since(start).Milliseconds()
		return report, false
	}

	timeout := s.timeout
	if timeout <= 0 {
		timeout = defaultProjectSmokeTimeout
	}
	turnCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	runner := s.runTurn
	if runner == nil {
		runner = acp.Run
	}
	obs, runErr := runner(turnCtx, turn)
	if errors.Is(runErr, acp.ErrCleanupPending) {
		cleanupPending = true
		return domain.ProjectSmokeReport{}, true
	}
	report.DurationMS = time.Since(start).Milliseconds()
	if obs.Adapter != nil {
		report.AdapterName = *obs.Adapter
	}
	if obs.AdapterVersion != nil {
		report.AdapterVersion = *obs.AdapterVersion
	}

	mcpVerified := false
	if target.transport == acp.ArtelTransportMCP {
		mcpVerified = verifySmokeMCPAck(ackPath, nonce)
		report.MCPVerified = mcpVerified
	}
	classifySmokeReport(&report, target.transport, mcpVerified, obs, runErr, turnCtx.Err())
	return report, false
}

func createPrivateSmokeTempDir(repoRoots, forbiddenRoots []string) (string, error) {
	absBase, err := filepath.Abs(os.TempDir())
	if err != nil {
		return "", errors.New("cannot resolve absolute temporary directory")
	}
	resolved, err := filepath.EvalSymlinks(absBase)
	if err != nil || !filepath.IsAbs(resolved) {
		return "", errors.New("cannot resolve canonical temporary directory")
	}
	base := filepath.Clean(resolved)
	if dirLooksLikeGitRepository(base) || pathWithinAnyRoot(repoRoots, base) || pathWithinAnyRoot(forbiddenRoots, base) {
		return "", errors.New("temporary directory is inside a Git checkout, project repository, or protected daemon path")
	}
	dir, err := os.MkdirTemp(base, "artel-smoke-*")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil { // #nosec G302 -- private 0700 directory for disposable smoke run
		_ = os.RemoveAll(dir)
		return "", err
	}
	if pathOverlapsAnyRoot(dir, repoRoots) || pathOverlapsAnyRoot(dir, forbiddenRoots) {
		_ = os.RemoveAll(dir)
		return "", errors.New("smoke directory overlaps project repository or protected daemon path")
	}
	return dir, nil
}

func generateSmokeNonce() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func buildSmokeTurn(smokeDir string, target resolvedSmokeTarget, cleanupLock *os.File) (acp.Turn, string, string, error) {
	workDir := filepath.Join(smokeDir, "work")
	if err := os.Mkdir(workDir, 0o700); err != nil {
		return acp.Turn{}, "", "", err
	}
	turn := acp.Turn{
		Profile:      target.profile,
		Workspace:    workDir,
		Artelctl:     target.artelctl,
		Prompt:       "Artel live smoke check. Do not modify files or run shell commands. Reply with OK and finish.",
		CleanupLock:  cleanupLock,
		BlockedPaths: target.repoRoots,
	}
	if target.transport != acp.ArtelTransportMCP {
		return turn, "", "", nil
	}
	if target.artelctl == "" {
		return acp.Turn{}, "", "", errors.New("artelctl binary required for MCP smoke probe")
	}
	nonce, err := generateSmokeNonce()
	if err != nil {
		return acp.Turn{}, "", "", err
	}
	probeDir := filepath.Join(smokeDir, "probe")
	if err := os.Mkdir(probeDir, 0o700); err != nil {
		return acp.Turn{}, "", "", err
	}
	probePath := filepath.Join(probeDir, "probe.json")
	ackPath := filepath.Join(probeDir, "ack.json")
	rawProbe, err := json.Marshal(smokeMCPProbeFile{
		Marker:  smokeMCPProbeMarker,
		Nonce:   nonce,
		AckFile: ackPath,
	})
	if err != nil {
		return acp.Turn{}, "", "", err
	}
	if err := local.WritePrivateFile(probePath, rawProbe, false); err != nil {
		return acp.Turn{}, "", "", err
	}
	turn.MCPServer = &acp.MCPStdioServer{
		Name:    "artel",
		Command: target.artelctl,
		Args:    []string{"mcp", "--probe-file", probePath},
	}
	turn.MCPRequired = true
	if target.transportSource == "explicit" {
		turn.MCPTargetAdapter = ""
		turn.MCPAllowUnknownAdapter = true
	} else {
		// Mirror production automatic MCP attachment policy so smoke never
		// reports mcp_verified=true when live dispatch would decline MCP.
		turn.MCPTargetAdapter = acp.AdapterAgy
		turn.MCPAllowUnknownAdapter = acp.SupportsArtelStdioMCP(target.profile.Command)
	}
	turn.MCPAllowedTools = []string{smokeMCPPingTool}
	turn.MCPPrompt = "Artel live MCP smoke check. Call the MCP tool " + smokeMCPPingTool + " with {\"nonce\":\"" + nonce + "\"}, do not modify files or run shell commands, then finish."
	return turn, nonce, ackPath, nil
}

func decodeStrictSmokeJSON(raw []byte, dst any) error {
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

func verifySmokeMCPAck(ackPath, expectedNonce string) bool {
	if ackPath == "" || expectedNonce == "" {
		return false
	}
	raw, err := local.ReadPrivateFile(ackPath)
	if err != nil {
		return false
	}
	var ack smokeMCPAckFile
	if err := decodeStrictSmokeJSON(raw, &ack); err != nil {
		return false
	}
	return ack.Marker == smokeMCPAckMarker && ack.Nonce == expectedNonce
}

func classifySmokeReport(
	report *domain.ProjectSmokeReport,
	transport string,
	mcpVerified bool,
	obs acp.TurnObservation,
	runErr, ctxErr error,
) {
	stopReason := ""
	if obs.StopReason != nil {
		stopReason = *obs.StopReason
	}
	if runErr == nil && (stopReason == "" || stopReason == "end_turn") {
		if transport == acp.ArtelTransportMCP && !mcpVerified {
			report.OK = false
			report.Diagnosis = domain.SmokeDiagnosisMCPBlocked
			report.Message = "adapter completed smoke turn without completing verified artel_smoke_ping MCP nonce call"
			report.NextAction = "Check adapter MCP server support, sandbox permissions, and artel_transport settings."
			return
		}
		report.OK = true
		report.Diagnosis = domain.SmokeDiagnosisOK
		if transport == acp.ArtelTransportMCP {
			report.Message = "live adapter turn and probe-only MCP nonce verification succeeded"
		} else {
			report.Message = "live adapter turn succeeded"
		}
		return
	}

	report.OK = false
	if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(ctxErr, context.DeadlineExceeded) || obs.FailureKind == acp.FailureTimeout {
		report.Diagnosis = domain.SmokeDiagnosisTimeout
		report.Message = "live adapter smoke turn timed out"
		report.NextAction = "Verify network/proxy reachability and provider responsiveness, then retry with a new idempotency key."
		return
	}
	if obs.RPCErrorCategory == acp.RPCErrorCategoryUnexpectedHTMLResponse {
		report.Diagnosis = domain.SmokeDiagnosisProxyError
		report.Message = "adapter received an unexpected HTML response during JSON-RPC call (likely missing proxy configuration)"
		report.NextAction = "Configure explicit proxy env vars (e.g. NODE_USE_ENV_PROXY=1, HTTP_PROXY, HTTPS_PROXY, NO_PROXY) in the profile command."
		return
	}
	switch obs.FailureKind {
	case acp.FailurePreflight:
		report.Diagnosis = domain.SmokeDiagnosisConfigError
		report.Message = "adapter preflight failed before launch"
		report.NextAction = "Run artelctl projects readiness and verify adapter binary and private profile HOME permissions."
	case acp.FailureSpawn, acp.FailureInit, acp.FailureWireError:
		report.Diagnosis = domain.SmokeDiagnosisAdapterCrash
		report.Message = "adapter failed during startup or ACP initialization"
		report.NextAction = "Verify adapter installation, runtime dependencies, and clean stdout without npm auto-install output."
	case acp.FailureConfig:
		if transport == acp.ArtelTransportMCP && !obs.MCPAttached {
			report.Diagnosis = domain.SmokeDiagnosisMCPBlocked
			report.Message = "Artel MCP server could not be attached for this adapter/profile configuration"
			report.NextAction = "Check adapter MCP server support, sandbox permissions, and explicit artel_transport=mcp configuration."
			return
		}
		report.Diagnosis = domain.SmokeDiagnosisModelUnavailable
		report.Message = "configured model or session option was rejected by the adapter"
		report.NextAction = "Check the exact model ID and level supported by the adapter in its private profile HOME."
	case acp.FailureSession, acp.FailureRPCError:
		if strings.Contains(strings.ToLower(obs.FailureStage), "session") {
			report.Diagnosis = domain.SmokeDiagnosisAuthMissing
			report.Message = "adapter failed during session setup or prompt (check provider authentication or proxy)"
			report.NextAction = "Authenticate the provider inside the profile's dedicated private HOME and retry smoke."
			return
		}
		report.Diagnosis = domain.SmokeDiagnosisUnknownError
		report.Message = "adapter returned an RPC error during smoke turn"
		report.NextAction = "Check provider login, proxy configuration, and model availability under the profile HOME."
	default:
		report.Diagnosis = domain.SmokeDiagnosisUnknownError
		report.Message = "live adapter smoke turn did not finish cleanly"
		report.NextAction = "Check adapter login, proxy settings, and profile configuration, then retry with a new idempotency key."
	}
}
