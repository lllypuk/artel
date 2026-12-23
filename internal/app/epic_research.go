package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/worktree"
)

const (
	// DefaultResearchTimeout bounds one read-only research turn when Request.Timeout is zero.
	DefaultResearchTimeout = 300 * time.Second
	// MaxResearchTimeout caps caller-specified research turn timeouts.
	MaxResearchTimeout = 3600 * time.Second

	researchRuntimeDirName    = ".research-runtime"
	researchCleanupLockBudget = 15 * time.Second
)

var (
	// ErrEmptyResearchOutput reports that a completed research turn emitted no
	// non-whitespace text output.
	ErrEmptyResearchOutput = errors.New("research turn produced empty output")

	// ErrResearchVerifyFailed reports that independent post-turn Git verification
	// rejected the temporary detached worktree state.
	ErrResearchVerifyFailed = errors.New("research turn post-run verification failed")

	// ErrResearchRuntimeCleanup reports that the ephemeral research HOME/TMPDIR
	// directory could not be safely removed.
	ErrResearchRuntimeCleanup = errors.New("research runtime directory cleanup failed")
)

func probeResearchMode(mode acp.ResearchMode) error {
	researchHooksMu.RLock()
	supervisionFn := probeResearchSupervision
	isolationFn := probeResearchIsolation
	researchHooksMu.RUnlock()
	return acp.ProbeResearchModeWith(mode, supervisionFn, isolationFn)
}

var (
	researchHooksMu               sync.RWMutex
	probeResearchSupervision      = acp.ProbeResearchSupervision
	probeResearchIsolation        = acp.ProbeResearchIsolation
	runResearchACP                = acp.RunResearch
	afterResearchTurnBeforeVerify func(worktreePath string)
	beforeResearchCleanupHook     func(worktreePath, runtimeRoot string)
)

// ResearchExecutor executes one isolated, read-only ACP research turn against
// a fresh temporary detached Git worktree at a pinned commit SHA.
//
// It is intentionally separate from ACPWorkers and RequestWorkspaces so
// ordinary development turns remain unchanged; queue scheduling and proposal
// persistence integrate by calling ResearchExecutor.Run.
type ResearchExecutor struct {
	DataDir string
	// ForbiddenRoots protects worktree and ephemeral runtime placement from
	// overlapping daemon state, executables, or external roots (for example
	// WorkspaceForbiddenRoots). It is NOT used to deny read access to shared
	// executables under /usr.
	ForbiddenRoots []string
	// PrivateReadDeniedPaths protects path validation for both modes and
	// denies Landlock reads. Native command isolation depends on the adapter.
	PrivateReadDeniedPaths []string
	CleanupLock            *os.File
	// LockProject optionally serializes per-project Git worktree add/remove
	// operations with an external project lock during queue integration.
	LockProject func(ctx context.Context, projectRoot string) (unlock func(), err error)

	mu                 sync.Mutex
	locks              map[string]chan struct{}
	cleanupWaitTimeout time.Duration
	pendingCleanups    sync.WaitGroup
}

// ResearchPrivateDeniedPaths lists private roots for path validation and the
// Landlock read restrictions. Shared executables are excluded. In native mode
// the adapter enforces its own command policy and receives its designated HOME.
func ResearchPrivateDeniedPaths(paths local.Paths, instance string, config acp.Config) []string {
	grants := GrantDirectory(paths.DataDir, instance)
	roots := make([]string, 0, 4+4*len(config.Projects)+len(config.Profiles)+2*len(config.ReviewProfiles)+len(config.ResearchProfiles))
	for _, p := range []string{paths.DataDir, paths.TokenFile, grants, ReviewsRoot(paths.DataDir)} {
		if p != "" {
			roots = append(roots, p)
		}
	}
	for _, prof := range config.Profiles {
		if prof.Home != "" {
			roots = append(roots, prof.Home)
		}
	}
	for _, rev := range config.ReviewProfiles {
		for _, p := range []string{rev.ConfigDir, rev.Home} {
			if p != "" {
				roots = append(roots, p)
			}
		}
	}
	for _, res := range config.ResearchProfiles {
		if res.Profile != nil && res.Profile.Home != "" {
			roots = append(roots, res.Profile.Home)
		}
	}
	for _, proj := range config.Projects {
		if proj.Coordinator.Home != "" {
			roots = append(roots, proj.Coordinator.Home)
		}
		if proj.Developer.Home != "" {
			roots = append(roots, proj.Developer.Home)
		}
		if proj.Research != nil && proj.Research.Profile != nil {
			roots = append(roots, proj.Research.Profile.Home)
		}
		if proj.Review != nil {
			for _, p := range []string{proj.Review.ConfigDir, proj.Review.Home} {
				if p != "" {
					roots = append(roots, p)
				}
			}
		}
	}
	return roots
}

// ResearchRequest defines the inputs for one read-only coordinator research turn.
type ResearchRequest struct {
	ProjectRoot           string
	ExpectedRepoCommonDir string
	PinnedSHA             string
	Profile               acp.Profile
	Executable            string
	Dependencies          []acp.LaunchDependency
	Mode                  acp.ResearchMode
	SandboxOption         *acp.Option
	Prompt                string
	AllowedReadPaths      []string
	BlockedLaunchPaths    []string
	Timeout               time.Duration
	MaxOutputBytes        int
	BeforeLaunch          func() error
	BeforePrompt          func(ctx context.Context, sessionID string, info acp.SessionInfo) error
}

// ResearchOutcome holds the verified output and observation of a single
// completed research turn. Output is populated only after supervised
// execution, confirmed descendant reaping, independent post-turn Git
// verification, and successful cleanup of all ephemeral turn directories.
type ResearchOutcome struct {
	BaseRevision  string
	RepoCommonDir string
	Output        string
	Observation   acp.TurnObservation
}

type ephemeralResearchRuntime struct {
	root    string
	homeDir string
	tmpDir  string
	dev     uint64
	ino     uint64
	cleaned bool
}

// Run executes one isolated read-only research turn and returns a populated
// ResearchOutcome only when every preflight, execution, reaping, Git
// verification, and cleanup gate succeeds.
func (e *ResearchExecutor) Run(ctx context.Context, req ResearchRequest) (ResearchOutcome, error) {
	timeout, err := e.validateRequest(req)
	if err != nil {
		return ResearchOutcome{Observation: acp.TurnObservation{FailureKind: acp.FailurePreflight}}, err
	}
	researchHooksMu.RLock()
	runFn := runResearchACP
	afterTurnHook := afterResearchTurnBeforeVerify
	beforeCleanupHook := beforeResearchCleanupHook
	researchHooksMu.RUnlock()

	if err := probeResearchMode(req.Mode); err != nil {
		return ResearchOutcome{Observation: acp.TurnObservation{FailureKind: acp.FailurePreflight}}, err
	}

	turnCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	wt, err := e.prepareWorktreeLocked(turnCtx, req)
	if err != nil {
		kind := acp.FailurePreflight
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(turnCtx.Err(), context.DeadlineExceeded) {
			kind = acp.FailureTimeout
		}
		return ResearchOutcome{Observation: acp.TurnObservation{FailureKind: kind}}, err
	}
	rt, err := e.createEphemeralRuntime(wt)
	if err != nil {
		cleanupErr := e.cleanupWorktreeLocked(ctx, req.ProjectRoot, wt)
		return ResearchOutcome{Observation: acp.TurnObservation{FailureKind: acp.FailurePreflight}}, joinPrimaryAndCleanup(err, cleanupErr)
	}

	var cleanupOnce sync.Once
	var cleanupResult error
	cleanupAll := func() error {
		cleanupOnce.Do(func() {
			if beforeCleanupHook != nil {
				beforeCleanupHook(wt.Path, rt.root)
			}
			rtErr := rt.cleanup()
			wtErr := e.cleanupWorktreeLocked(ctx, req.ProjectRoot, wt)
			cleanupResult = errors.Join(wtErr, rtErr)
		})
		return cleanupResult
	}
	defer func() { _ = cleanupAll() }()

	var acpBeforePrompt func(sessionID string, info acp.SessionInfo) error
	if req.BeforePrompt != nil {
		acpBeforePrompt = func(sessionID string, info acp.SessionInfo) error {
			if err := turnCtx.Err(); err != nil {
				return err
			}
			return req.BeforePrompt(turnCtx, sessionID, info)
		}
	}

	home, denied := rt.homeDir, e.deniedPaths(req.Profile.Home)
	if req.Mode == acp.ResearchNative {
		home = req.Profile.Home
		denied = slices.DeleteFunc(denied, func(path string) bool { return path == home })
	}
	acpTurn := acp.ResearchTurn{
		Profile:              req.Profile,
		Executable:           req.Executable,
		Dependencies:         slices.Clone(req.Dependencies),
		Mode:                 req.Mode,
		SandboxOption:        req.SandboxOption,
		Workspace:            wt.Path,
		RepoCommonDir:        wt.RepoCommonDir,
		ProjectRoot:          wt.ProjectRoot,
		ManagedWorktreesRoot: e.DataDir + ".worktrees",
		HomeDir:              home,
		TempDir:              rt.tmpDir,
		AllowedReadPaths:     slices.Clone(req.AllowedReadPaths),
		DeniedPaths:          denied,
		BlockedLaunchPaths:   slices.Clone(req.BlockedLaunchPaths),
		Prompt:               buildResearchPrompt(wt.BaseRevision, req.Prompt),
		MaxOutputBytes:       req.MaxOutputBytes,
		BeforePrompt:         acpBeforePrompt,
		CleanupLock:          e.CleanupLock,
	}

	if req.BeforeLaunch != nil {
		if err := req.BeforeLaunch(); err != nil {
			return ResearchOutcome{Observation: acp.TurnObservation{FailureKind: acp.FailurePreflight}}, joinPrimaryAndCleanup(err, cleanupAll())
		}
	}
	acpRes, turnErr := runFn(turnCtx, acpTurn)
	if turnErr != nil {
		// When descendant reaping is unconfirmed (ErrCleanupPending), skip
		// post-turn Git verification and withhold any output.
		cleanupErr := cleanupAll()
		return ResearchOutcome{Observation: acpRes.Observation}, joinPrimaryAndCleanup(turnErr, cleanupErr)
	}
	if obs, tErr := researchTurnCtxErr(turnCtx, acpRes.Observation); tErr != nil {
		cleanupErr := cleanupAll()
		return ResearchOutcome{Observation: obs}, joinPrimaryAndCleanup(tErr, cleanupErr)
	}

	if afterTurnHook != nil {
		afterTurnHook(wt.Path)
	}
	if err := wt.VerifyClean(turnCtx); err != nil {
		obs, _ := researchTurnCtxErr(turnCtx, acpRes.Observation)
		cleanupErr := cleanupAll()
		return ResearchOutcome{Observation: obs}, joinPrimaryAndCleanup(fmt.Errorf("%w: %w", ErrResearchVerifyFailed, err), cleanupErr)
	}
	if strings.TrimSpace(acpRes.Output) == "" {
		cleanupErr := cleanupAll()
		return ResearchOutcome{Observation: acpRes.Observation}, joinPrimaryAndCleanup(ErrEmptyResearchOutput, cleanupErr)
	}
	if err := cleanupAll(); err != nil {
		return ResearchOutcome{Observation: acpRes.Observation}, err
	}
	if obs, tErr := researchTurnCtxErr(turnCtx, acpRes.Observation); tErr != nil {
		return ResearchOutcome{Observation: obs}, tErr
	}
	return ResearchOutcome{
		BaseRevision:  wt.BaseRevision,
		RepoCommonDir: wt.RepoCommonDir,
		Output:        acpRes.Output,
		Observation:   acpRes.Observation,
	}, nil
}

func researchTurnCtxErr(turnCtx context.Context, obs acp.TurnObservation) (acp.TurnObservation, error) {
	err := turnCtx.Err()
	if err == nil {
		return obs, nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		obs.FailureKind = acp.FailureTimeout
	}
	return obs, err
}

func (e *ResearchExecutor) validateRequest(req ResearchRequest) (time.Duration, error) {
	if e == nil || e.DataDir == "" || !filepath.IsAbs(e.DataDir) || filepath.Clean(e.DataDir) != e.DataDir {
		return 0, errors.New("research executor requires a clean absolute DataDir")
	}
	if req.ProjectRoot == "" || req.PinnedSHA == "" {
		return 0, errors.New("research request requires ProjectRoot and PinnedSHA")
	}
	if strings.TrimSpace(req.Prompt) == "" || !utf8.ValidString(req.Prompt) {
		return 0, errors.New("research request requires a non-empty UTF-8 prompt")
	}
	timeout := req.Timeout
	if timeout == 0 {
		timeout = DefaultResearchTimeout
	}
	if timeout < 0 || timeout > MaxResearchTimeout {
		return 0, errors.New("research request timeout out of bounds")
	}
	return timeout, nil
}

func (e *ResearchExecutor) lockProject(ctx context.Context, projectRoot string) (func(), error) {
	if e.LockProject != nil {
		return e.LockProject(ctx, projectRoot)
	}
	e.mu.Lock()
	if e.locks == nil {
		e.locks = make(map[string]chan struct{})
	}
	slot := e.locks[projectRoot]
	if slot == nil {
		slot = make(chan struct{}, 1)
		e.locks[projectRoot] = slot
	}
	e.mu.Unlock()
	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (e *ResearchExecutor) worktreeManager() worktree.Manager {
	return worktree.Manager{
		DataDir:        e.DataDir,
		ForbiddenRoots: slices.Clone(e.ForbiddenRoots),
	}
}

func (e *ResearchExecutor) prepareWorktreeLocked(ctx context.Context, req ResearchRequest) (*worktree.ResearchWorktree, error) {
	unlock, err := e.lockProject(ctx, req.ProjectRoot)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return e.worktreeManager().PrepareResearchWorktree(ctx, req.ProjectRoot, req.ExpectedRepoCommonDir, req.PinnedSHA)
}

func (e *ResearchExecutor) cleanupWaitBudget() time.Duration {
	e.mu.Lock()
	d := e.cleanupWaitTimeout
	e.mu.Unlock()
	if d > 0 {
		return d
	}
	return researchCleanupLockBudget
}

func (e *ResearchExecutor) cleanupWorktreeLocked(ctx context.Context, projectRoot string, wt *worktree.ResearchWorktree) error {
	if wt == nil {
		return nil
	}
	cleanCtx := context.WithoutCancel(ctx)
	waitBudget := e.cleanupWaitBudget()
	lockAcquired := make(chan struct{})
	done := make(chan error, 1)
	e.pendingCleanups.Add(1)
	go func() {
		defer e.pendingCleanups.Done()
		unlock, err := e.lockProject(cleanCtx, projectRoot)
		if err != nil {
			done <- wt.AbandonCleanup(fmt.Errorf("%w: could not acquire project lock for cleanup: %w", worktree.ErrResearchCleanupFailed, err))
			return
		}
		close(lockAcquired)
		if unlock != nil {
			defer unlock()
		}
		done <- wt.Cleanup(cleanCtx)
	}()
	timer := time.NewTimer(waitBudget)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-lockAcquired:
		return <-done
	case <-timer.C:
		return fmt.Errorf("%w: timed out waiting for project lock; cleanup continues asynchronously", worktree.ErrResearchCleanupFailed)
	}
}

func (e *ResearchExecutor) createEphemeralRuntime(wt *worktree.ResearchWorktree) (*ephemeralResearchRuntime, error) {
	if err := local.CheckNoSymlinks(e.DataDir); err != nil {
		return nil, errors.New("research DataDir must not traverse symlinks")
	}
	worktreesRoot := e.DataDir + ".worktrees"
	if err := local.EnsurePrivateDir(worktreesRoot); err != nil {
		return nil, err
	}
	runtimeParent := filepath.Join(worktreesRoot, researchRuntimeDirName)
	if err := local.CheckNoSymlinks(runtimeParent); err != nil {
		return nil, err
	}
	if err := local.EnsurePrivateDir(runtimeParent); err != nil {
		return nil, err
	}
	root := filepath.Join(runtimeParent, uuid.NewV4().String())
	if err := local.EnsurePrivateDir(root); err != nil {
		return nil, err
	}
	homeDir := filepath.Join(root, "home")
	tmpDir := filepath.Join(root, "tmp")
	if err := local.EnsurePrivateDir(homeDir); err != nil {
		_ = os.RemoveAll(root)
		return nil, err
	}
	if err := local.EnsurePrivateDir(tmpDir); err != nil {
		_ = os.RemoveAll(root)
		return nil, err
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		_ = os.RemoveAll(root)
		return nil, errors.New("research runtime directory unavailable")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		_ = os.RemoveAll(root)
		return nil, errors.New("research runtime stat unavailable")
	}
	if err := e.validateRuntimeOverlaps(root, wt); err != nil {
		_ = os.RemoveAll(root)
		return nil, err
	}
	return &ephemeralResearchRuntime{
		root:    root,
		homeDir: homeDir,
		tmpDir:  tmpDir,
		dev:     st.Dev,
		ino:     st.Ino,
	}, nil
}

func (e *ResearchExecutor) validateRuntimeOverlaps(root string, wt *worktree.ResearchWorktree) error {
	for _, protected := range []string{wt.Path, wt.RepoCommonDir, e.DataDir} {
		if within(root, protected) || within(protected, root) {
			return errors.New("research runtime directory overlaps repository or daemon paths")
		}
	}
	for _, forbidden := range e.ForbiddenRoots {
		if forbidden != "" && (within(root, forbidden) || within(forbidden, root)) {
			return errors.New("research runtime directory overlaps forbidden path")
		}
	}
	return nil
}

func (r *ephemeralResearchRuntime) cleanup() error {
	if r == nil || r.cleaned || r.root == "" {
		return nil
	}
	if err := local.CheckNoSymlinks(filepath.Dir(r.root)); err != nil {
		return fmt.Errorf("%w: unsafe runtime parent", ErrResearchRuntimeCleanup)
	}
	info, err := os.Lstat(r.root)
	if errors.Is(err, os.ErrNotExist) {
		r.cleaned = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrResearchRuntimeCleanup, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: runtime directory replaced", ErrResearchRuntimeCleanup)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Dev != r.dev || st.Ino != r.ino {
		return fmt.Errorf("%w: runtime directory identity mismatch", ErrResearchRuntimeCleanup)
	}
	if err := os.RemoveAll(r.root); err != nil {
		return fmt.Errorf("%w: %w", ErrResearchRuntimeCleanup, err)
	}
	if _, err := os.Lstat(r.root); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: runtime directory still present", ErrResearchRuntimeCleanup)
	}
	r.cleaned = true
	return nil
}

func (e *ResearchExecutor) deniedPaths(profileHome string) []string {
	denied := make([]string, 0, len(e.PrivateReadDeniedPaths)+2)
	denied = append(denied, e.DataDir)
	denied = append(denied, e.PrivateReadDeniedPaths...)
	if profileHome != "" {
		denied = append(denied, profileHome)
	}
	return denied
}

func buildResearchPrompt(pinnedSHA, userPrompt string) string {
	return fmt.Sprintf(
		"Read-only research mode (режим чтения). You are inspecting a temporary detached Git checkout pinned at commit %s.\n"+
			"Do not modify files, the Git index, HEAD, branches, refs, or any external state. Do not run implementation mutations or publish anything.\n"+
			"Return your grounded research result directly in your ACP response.\n\n%s",
		pinnedSHA,
		userPrompt,
	)
}

func joinPrimaryAndCleanup(primary, cleanupErr error) error {
	if cleanupErr == nil {
		return primary
	}
	return errors.Join(primary, cleanupErr)
}
