package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

var runACP = acp.Run

type ACPWorkers struct {
	Config               acp.Config
	Database             *store.Store
	Paths                local.Paths
	OwnerToken, Endpoint string
	Daemon               *local.DaemonRecord
	// CleanupLock optionally supplies an already-acquired ACP cleanup lock
	// after startup reconciliation; Run acquires, recovers, and closes its own
	// lock only when CleanupLock is nil.
	CleanupLock    *os.File
	Workspaces     *RequestWorkspaces
	BackgroundWork BackgroundWorkRunner
	// CheckAdmission fences new claims and launches when daemon ownership is lost.
	CheckAdmission func() error
}

// ServicedCoordinatorProjectsFromACP returns the set of project IDs that have a
// configured coordinator profile in cfg. Unlike ServicedReviewProjectsFromACP,
// projects without a revmux review block are included.
func ServicedCoordinatorProjectsFromACP(cfg acp.Config) map[string]bool {
	out := make(map[string]bool, len(cfg.Projects))
	for id, proj := range cfg.Projects {
		if len(proj.Coordinator.Command) > 0 && proj.Coordinator.Home != "" && proj.Coordinator.Model != "" {
			out[id] = true
		}
	}
	return out
}

// ReviewsRoot returns the private directory storing isolated revmux tasks
// and artifacts alongside dataDir.
func ReviewsRoot(dataDir string) string {
	return filepath.Clean(dataDir) + ".reviews"
}

// WorkspaceForbiddenRoots keeps HTTP and ACP workspace checks on the same paths.
func WorkspaceForbiddenRoots(paths local.Paths, instance string, config acp.Config) []string {
	grants := GrantDirectory(paths.DataDir, instance)
	roots := make([]string, 0, 4+5*len(config.Projects))
	for _, p := range []string{paths.TokenFile, grants, config.Artelctl, ReviewsRoot(paths.DataDir)} {
		if p != "" {
			roots = append(roots, p)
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
			for _, p := range []string{proj.Review.Binary, proj.Review.AgyBin, proj.Review.ConfigDir, proj.Review.Home} {
				if p != "" {
					roots = append(roots, p)
				}
			}
		}
	}
	return roots
}

func (w *ACPWorkers) Run(ctx context.Context) error {
	instance, err := w.Database.RequestInstance(ctx)
	if err != nil {
		return err
	}
	lock := w.CleanupLock
	if lock == nil {
		lock, err = acp.AcquireCleanupLock(ctx, w.Paths.DataDir)
		if err != nil {
			return err
		}
		defer func() { _ = lock.Close() }()
	}
	grants := w.grantDirectory(instance)
	if err = prepareGrantDirectory(grants); err != nil {
		return err
	}
	defer func() { _ = os.Remove(grants) }()
	if w.CleanupLock == nil {
		if err = w.Database.RecoverACP(ctx); err != nil {
			return err
		}
		if err = w.Database.ReconcileUnservicedReviews(ctx, ServicedReviewProjectsFromACP(w.Config)); err != nil {
			return err
		}
		if err = w.Database.ReconcileUnservicedEpicResearch(ctx, ServicedCoordinatorProjectsFromACP(w.Config)); err != nil {
			return err
		}
	}
	workspaces := w.Workspaces
	if workspaces == nil {
		workspaces = NewRequestWorkspaces(w.Database, w.Paths.DataDir, WorkspaceForbiddenRoots(w.Paths, instance, w.Config)...)
		workspaces.SetReviewPolicies(ReviewPoliciesFromACP(w.Config))
	}
	bg := w.BackgroundWork
	if bg == nil {
		research := NewEpicResearchQueueHandler(w.Database, w.Paths, instance, w.Config)
		research.CheckAdmission = w.CheckAdmission
		bg = NewBackgroundOperations(WithEpicResearch(research))
	}
	workers, cancel := context.WithCancel(ctx)
	defer cancel()
	projectLimits := make(map[string]int, len(w.Config.Projects))
	for id, p := range w.Config.Projects {
		projectLimits[id] = p.EffectiveMaxConcurrentRequests()
	}
	var wg sync.WaitGroup
	failed := make(chan error, len(w.Config.Projects))
	for id, p := range w.Config.Projects {
		wg.Go(func() {
			if e := w.project(workers, instance, id, p, projectLimits, lock, workspaces, bg); e != nil && workers.Err() == nil {
				failed <- e
				cancel()
			}
		})
	}
	wg.Wait()
	select {
	case e := <-failed:
		return e
	default:
		return nil
	}
}

func signalSlotWake(wake chan<- struct{}) {
	if wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

func (w *ACPWorkers) project(ctx context.Context, instance, id string, p acp.Project, projectLimits map[string]int, lock *os.File, workspaces *RequestWorkspaces, bg BackgroundWorkRunner) error {
	limit := p.EffectiveMaxConcurrentRequests()
	profileResolver := func(participant, workspace string) store.ACPTurnProfile {
		profile := p.Developer
		if participant == domain.Coordinator {
			profile = p.Coordinator
		}
		meta := profile.SafeMeta(workspace)
		return store.ACPTurnProfile{
			Key:        meta.Key,
			Model:      meta.Model,
			LevelID:    meta.LevelID,
			LevelValue: meta.LevelValue,
		}
	}
	if limit <= 1 {
		return w.projectSlot(ctx, instance, id, p, 1, projectLimits, profileResolver, lock, workspaces, bg, nil)
	}
	slotCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	wake := make(chan struct{}, 1)
	failed := make(chan error, limit)
	var wg sync.WaitGroup
	for range limit {
		wg.Go(func() {
			if e := w.projectSlot(slotCtx, instance, id, p, limit, projectLimits, profileResolver, lock, workspaces, bg, wake); e != nil && slotCtx.Err() == nil {
				failed <- e
				cancel()
			}
		})
	}
	wg.Wait()
	select {
	case e := <-failed:
		return e
	default:
		return nil
	}
}

func (w *ACPWorkers) projectSlot(
	ctx context.Context,
	instance, id string,
	p acp.Project,
	limit int,
	projectLimits map[string]int,
	profileResolver func(participant, workspace string) store.ACPTurnProfile,
	lock *os.File,
	workspaces *RequestWorkspaces,
	bg BackgroundWorkRunner,
	wake chan struct{},
) error {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	claimOpts := store.ProjectWorkClaimOptions{
		MaxConcurrent:   limit,
		ProjectLimits:   projectLimits,
		ReviewMaxRounds: projectReviewMaxRounds(p),
		Profile:         profileResolver,
	}
	if bg != nil {
		bg.ApplyClaimOptions(&claimOpts)
	}
	for ctx.Err() == nil {
		work, err := w.claimProjectWork(ctx, id, claimOpts)
		if err != nil {
			return err
		}
		if work == nil {
			select {
			case <-ctx.Done():
			case <-wake:
			case <-ticker.C:
			}
			continue
		}
		signalSlotWake(wake)
		if work.Review != nil {
			if err = w.runReview(ctx, work.Review, p.Review, lock, workspaces); err != nil {
				return err
			}
			signalSlotWake(wake)
			continue
		}
		if work.BackgroundKind() != "" {
			if bg == nil {
				return fmt.Errorf("%w: %s", ErrUnsupportedBackgroundWork, work.BackgroundKind())
			}
			if err = w.checkAdmission(); err != nil {
				return err
			}
			if err = bg.Run(ctx, p, work, lock, workspaces); err != nil {
				return err
			}
			signalSlotWake(wake)
			continue
		}
		if err = w.runAssignmentTurn(ctx, instance, work.Assignment, p, lock, workspaces); err != nil {
			return err
		}
		signalSlotWake(wake)
	}
	return nil
}

func (w *ACPWorkers) runAssignmentTurn(ctx context.Context, instance string, a *store.ACPAssignment, p acp.Project, lock *os.File, workspaces *RequestWorkspaces) error {
	profile := p.Developer
	if a.Participant == domain.Coordinator {
		profile = p.Coordinator
	}
	turnCtx, cancel := context.WithTimeout(ctx, time.Duration(w.Config.TurnTimeoutSeconds)*time.Second)
	reason, obs, releaseKey, releaseMeta, err := w.turn(turnCtx, instance, a, profile, lock, workspaces)
	cancel()
	// On daemon shutdown leave the exact durable phase for startup reconciliation.
	if ctx.Err() != nil {
		return nil
	}
	if errors.Is(err, store.ErrACPNoLongerReady) {
		if err = w.checkAdmission(); err != nil {
			return err
		}
		// Release only after runACP has returned with confirmed adapter/descendant cleanup.
		return w.Database.ReleaseACPSetup(ctx, a, releaseKey, releaseMeta)
	}
	if err != nil {
		return err
	}
	if err = w.checkAdmission(); err != nil {
		return err
	}
	return w.Database.FinishACPWithObservation(ctx, a, reason, obs)
}

func (w *ACPWorkers) checkAdmission() error {
	if w.CheckAdmission == nil {
		return nil
	}
	return w.CheckAdmission()
}

func (w *ACPWorkers) claimProjectWork(ctx context.Context, id string, opts store.ProjectWorkClaimOptions) (*store.ClaimedProjectWork, error) {
	if err := w.checkAdmission(); err != nil {
		return nil, err
	}
	work, err := w.Database.ClaimProjectWork(ctx, id, opts)
	if err == nil && work != nil {
		err = w.checkAdmission()
	}
	return work, err
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func (w *ACPWorkers) safeRoots(workspace, home string) bool {
	for _, root := range []string{workspace, home} {
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil || resolved != root || within(root, w.Paths.DataDir) || within(w.Paths.DataDir, root) || within(root, w.Paths.TokenFile) {
			return false
		}
	}
	return true
}

// Keep grants outside the project, profile home and database. Scope the
// runtime directory to the exclusively locked store, even for a copied DB.
func (w *ACPWorkers) grantDirectory(instance string) string {
	return GrantDirectory(w.Paths.DataDir, instance)
}

func prepareGrantDirectory(dir string) error {
	if err := local.ValidatePrivateFileDestination(filepath.Join(dir, "grant")); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		// Endpoints and assignment files from a previous daemon are stale.
		if strings.HasSuffix(entry.Name(), ".grant") || strings.HasPrefix(entry.Name(), ".artel-") {
			if err = root.Remove(entry.Name()); err != nil {
				return err
			}
		}
	}
	return nil
}

func toStoreTurnCost(c *acp.Cost) *store.ACPTurnCost {
	if c == nil {
		return nil
	}
	return &store.ACPTurnCost{Amount: c.Amount, Currency: c.Currency}
}

func toStoreTurnFinish(obs acp.TurnObservation) store.ACPTurnFinish {
	return store.ACPTurnFinish{
		Adapter:                 obs.Adapter,
		AdapterVersion:          obs.AdapterVersion,
		FailureKind:             obs.FailureKind,
		SetupRetryable:          obs.SetupRetryable && !obs.PromptStarted,
		SetupMissingModelOption: obs.SetupMissingModelOption && !obs.PromptStarted,
		StopReason:              obs.StopReason,
		SessionReused:           obs.SessionReused,
		PromptFinished:          obs.PromptFinished,
		Usage: store.ACPTurnUsage{
			ModelCalls:        obs.Usage.ModelCalls,
			InputTokens:       obs.Usage.InputTokens,
			OutputTokens:      obs.Usage.OutputTokens,
			CachedReadTokens:  obs.Usage.CachedReadTokens,
			CachedWriteTokens: obs.Usage.CachedWriteTokens,
			ThoughtTokens:     obs.Usage.ThoughtTokens,
			TotalTokens:       obs.Usage.TotalTokens,
			Cost:              toStoreTurnCost(obs.Usage.Cost),
		},
		PrePromptSessionCost: toStoreTurnCost(obs.PrePromptSessionCost),
		SessionCost:          toStoreTurnCost(obs.SessionCost),
		ExplicitTurnCost:     obs.ExplicitTurnCost,
	}
}

func pendingMissingModelProfileMismatch(a *store.ACPAssignment, key string) bool {
	return a.SetupMissingModelRetries > 0 && (a.ProfileKey == "" || key != a.ProfileKey)
}

func (w *ACPWorkers) validateTurnPrerequisites(a *store.ACPAssignment, p acp.Profile) string {
	if !w.safeRoots(a.Workspace, p.Home) {
		return "workspace or profile home unavailable, changed, or overlaps private daemon state"
	}
	info, err := os.Stat(w.Config.Artelctl)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return "configured artelctl executable unavailable"
	}
	return ""
}

func turnPreviousSession(a *store.ACPAssignment, key string, skill *planningSkillTurn) string {
	if skill != nil || key != a.ProfileKey {
		return ""
	}
	return a.Session
}

func turnPersistedSession(sessionID string, skill *planningSkillTurn) string {
	if skill != nil {
		return ""
	}
	return sessionID
}

const (
	acpActivityInterval   = 200 * time.Millisecond
	acpActivityWriteLimit = 25 * time.Millisecond
)

type observedACPActivity struct {
	activity domain.ACPActivity
	at       time.Time
}

// bufferACPActivity keeps one sample and a wake signal. The reader never
// acquires a SQLite connection or waits for the writer to finish.
func bufferACPActivity(ctx context.Context, write func(context.Context, observedACPActivity)) func(domain.ACPActivity) {
	var latest atomic.Pointer[observedACPActivity]
	wake := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			}
			if ctx.Err() != nil {
				return
			}
			if sample := latest.Swap(nil); sample != nil {
				writeCtx, cancel := context.WithTimeout(ctx, acpActivityWriteLimit)
				write(writeCtx, *sample)
				cancel()
			}
			timer := time.NewTimer(acpActivityInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
	return func(activity domain.ACPActivity) {
		latest.Store(&observedACPActivity{activity: activity, at: time.Now().UTC()})
		signalSlotWake(wake)
	}
}

func (w *ACPWorkers) publishAssignmentGrant(instance string, a *store.ACPAssignment) (string, func(), string, error) {
	if err := w.checkAdmission(); err != nil {
		return "", nil, "", err
	}
	file := filepath.Join(w.grantDirectory(instance), a.Claim+".grant")
	credential := NewClaimCredential(w.OwnerToken, instance, a.RequestID, a.Participant, a.Claim)
	credential.Daemon = w.Daemon
	grant, err := json.Marshal(credential)
	if err != nil || local.WritePrivateFile(file, grant, false) != nil {
		return "", nil, "could not publish assignment credential", nil
	}
	cleanup := func() { _ = os.Remove(file) }
	if err = w.checkAdmission(); err != nil {
		cleanup()
		return "", nil, "", err
	}
	return file, cleanup, "", nil
}

func (w *ACPWorkers) turn(ctx context.Context, instance string, a *store.ACPAssignment, p acp.Profile, lock *os.File, workspaces *RequestWorkspaces) (string, store.ACPTurnFinish, string, store.ACPTurnStart, error) {
	key := p.Key(a.Workspace)
	if pendingMissingModelProfileMismatch(a, key) {
		return "ACP profile changed before pending missing-model-option retry", store.ACPTurnFinish{
			ProfileKey:  key,
			FailureKind: acp.FailureConfig,
		}, key, store.ACPTurnStart{}, nil
	}
	if reason := w.validateTurnPrerequisites(a, p); reason != "" {
		return reason, store.ACPTurnFinish{FailureKind: acp.FailurePreflight}, "", store.ACPTurnStart{}, nil
	}
	verified, err := workspaces.Prepare(ctx, a.RequestID, a.Workspace)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "ACP turn timed out during workspace preparation", store.ACPTurnFinish{FailureKind: acp.FailureTimeout}, "", store.ACPTurnStart{}, nil
		}
		if ctx.Err() != nil {
			return "", store.ACPTurnFinish{}, "", store.ACPTurnStart{}, nil
		}
		return SafeWorkspaceReason(err), store.ACPTurnFinish{FailureKind: acp.FailurePreflight}, "", store.ACPTurnStart{}, nil
	}
	if !w.safeRoots(verified.Binding.WorktreePath, p.Home) {
		return "workspace or profile home unavailable, changed, or overlaps private daemon state", store.ACPTurnFinish{FailureKind: acp.FailurePreflight}, "", store.ACPTurnStart{}, nil
	}
	planningSkill, blockReason, failureKind, cancelled := w.resolveTurnPlanningSkill(ctx, instance, a, verified.Binding, p.PlanningSkill)
	if cancelled {
		return "", store.ACPTurnFinish{}, "", store.ACPTurnStart{}, nil
	}
	if blockReason != "" {
		return blockReason, store.ACPTurnFinish{ProfileKey: key, FailureKind: failureKind}, "", store.ACPTurnStart{}, nil
	}
	file, cleanupGrant, publishReason, err := w.publishAssignmentGrant(instance, a)
	if err != nil {
		return "", store.ACPTurnFinish{}, "", store.ACPTurnStart{}, err
	}
	if publishReason != "" {
		return publishReason, store.ACPTurnFinish{FailureKind: acp.FailurePreflight}, "", store.ACPTurnStart{}, nil
	}
	defer cleanupGrant()
	var persistErr error
	var startMeta store.ACPTurnStart
	var observe func(domain.ACPActivity)
	activityCtx, cancelActivity := context.WithCancel(ctx)
	defer cancelActivity()
	turn := acp.Turn{Profile: p, CleanupLock: lock, Workspace: verified.Binding.WorktreePath, Endpoint: w.Endpoint, Artelctl: w.Config.Artelctl, CredentialFile: file, RequestID: a.RequestID, Participant: a.Participant, PreviousSession: turnPreviousSession(a, key, planningSkill), Prompt: assignmentPromptWithPlanningSkill(a, w.Config.Artelctl, w.Endpoint, file, planningSkill),
		BeforePrompt: func(s string, info acp.SessionInfo) error {
			if err := w.checkAdmission(); err != nil {
				persistErr = err
				return err
			}
			reused := info.SessionReused
			startMeta = store.ACPTurnStart{
				Adapter:        info.Adapter,
				AdapterVersion: info.AdapterVersion,
				SessionReused:  &reused,
			}
			persistErr = w.Database.StartACPPromptWithMeta(ctx, a, turnPersistedSession(s, planningSkill), key, startMeta)
			if persistErr == nil {
				observe = bufferACPActivity(activityCtx, func(ctx context.Context, sample observedACPActivity) {
					_, _ = w.Database.RecordACPActivity(ctx, a, sample.activity, sample.at)
				})
			}
			return persistErr
		},
		OnActivity: func(activity domain.ACPActivity) {
			if observe != nil {
				observe(activity)
			}
		}}
	runObs, err := runACP(ctx, turn)
	obs := toStoreTurnFinish(runObs)
	obs.ProfileKey = key
	if err != nil {
		reason, fErr := acpTurnFailure(err, persistErr, ctx.Err())
		if persistErr != nil || ctx.Err() != nil {
			obs.SetupRetryable = false
			obs.SetupMissingModelOption = false
		}
		if persistErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			obs.FailureKind = acp.FailureTimeout
		}
		return reason, obs, key, startMeta, fErr
	}
	return "", obs, key, startMeta, nil
}

func acpTurnFailure(runErr, persistErr, ctxErr error) (string, error) {
	switch {
	case errors.Is(runErr, acp.ErrCleanupPending):
		return "", runErr
	case errors.Is(persistErr, store.ErrACPNoLongerReady):
		return "", persistErr
	case persistErr != nil && errors.Is(ctxErr, context.DeadlineExceeded):
		return "ACP turn timed out during prompt setup", nil
	case persistErr != nil:
		return "", persistErr
	default:
		return runErr.Error(), nil
	}
}

func shellLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

const (
	epicChannelGuidance = `Before using the epic channel, follow any active planning skill instructions in this prompt. If its on_missing=block rule applies, stop immediately before any epic command or mutation, including epic-ack, epic-publish and message. A developer with consultation="pending" who can proceed (with an applicable skill, permitted fallback or no configured skill) sends one addressed planning reply via message --recipient coordinator and ends the turn without epic operations.
Check epic_key in requests show. If it is absent or empty, continue the ordinary request flow. A nonempty epic_key links the request to the channel for its (project_id, epic_key). Use the same assignment credential for epic commands. Publishing with epic-publish --text TEXT is voluntary. Publish only when the information changes a decision or action for a participant in a sibling request. Say whose decision or action it affects and distinguish a proposal from an agreement. Skip routine progress, test results and text acknowledgements. Epic operations neither wake participants nor complete a handoff. Use the current request channel for addressed messages.
To read unread epic messages, start epic-channel without --after or --history. Process items in order, following each nonzero next_after with --after until next_after is 0. After completing the pass, manually run epic-ack --through-seq SEQ using only the last items[].seq in the contiguous range you processed from the stored read position. If the pass was empty or interrupted, leave the cursor alone. After interruption restart unread without --after. Use epic-channel --history for reference independently of the read cursor and page the same way. Keep any later, unprocessed publication unread by acknowledging only what you processed. The server checks that the sequence exists, so taking a higher number from history or your own publication can hide a decision you skipped.`

	coordinatorAutonomyGuidance = `Choose the scope and whether to decompose based on the goal, project data, active constraints and already confirmed decisions: an unambiguous request can use one card; split dependent work via add-card --title TITLE [--depends-on UUID] in your chosen priority order. Decide reversible technical details yourself within the goal, project constraints and existing authority boundaries, without changing permissions, review rules, limits or delivery boundaries. Reuse explicitly confirmed owner decisions already available in this request's decisions, goal, channel or active project documents when they match the same project, meaning, scope and current context. When applying a confirmed decision, finish creating any needed cards and dependencies via add-card first (or use an already-created ready card without duplicating it) and briefly record the applied decision and its rationale in the request channel for a ready card in the same turn (without waking a dependency-blocked card); an informational message to owner does not wake any agent and is never a reason to end the turn by itself—continue in the same turn until a completed handoff, a legitimate owner wait via ask, or close. Do not ask again or pause for an already decided question within its valid scope. Never transfer decisions across projects or to a different meaning or scope; matching wording or an unanswered prior recommendation is not sufficient. When a genuine new owner choice is needed, especially for public behavior changes in a project with users, ask the owner with ask, concise options, scope and recommendation, then end the turn and wait only for the recorded answer (never treat silence as consent).`

	coordinatorPlanningConsultationGuidance = `For a simple, clear request, create ready cards directly with add-card without adding a consultation turn. For a complex or risky request where codebase verification of the design helps before implementation, selectively consult one developer instead of polling every developer: create the planned card with add-card --title TITLE --consultation (holding consultation="pending" so development cannot start yet), send one focused message --recipient CARD_ID stating the goal, constraints, your initial assumption/hypothesis and concrete questions about risks, stages, dependencies or checks, and end the turn. Prefer one consultation turn without extra phases or loops. When the developer replies in the channel, explicitly account for their proposal in the work plan and cards: you decide decomposition (adding any prerequisite or follow-up cards via add-card) and authorize the consulted card for development via approve-card --card CARD_ID --expected-version VERSION --reason TEXT [--title UPDATED_TITLE] [--depends-on UUID ...]. Keep technical choices within the team and use ask only for a genuine product choice for the owner with options and a recommendation.`

	coordinatorRequestPlanGuidance = `Shared request plan versions are optional and do not approve cards, start development, wake participants, complete a handoff or expand permissions. Read the latest plan and its diff with requests plan (or plan --version N), especially after session switches. When recording an agreed plan helps keep sessions aligned after creating cards while in_progress and outside review (and never before stopping for an active planning skill on_missing=block rule), save an immutable version with save-plan --expected-version N --text TEXT --card UUID [--card UUID ...] (0 for the first version, then the latest saved version; reuse --request-id only when retrying an unknown outcome with the same payload). The server snapshots card_id and depends_on atomically. On a plan version conflict (HTTP 409 with current_version), re-read plan, reconcile your update, and retry with a new --request-id and the current expected version.`

	developerPlanningConsultationGuidance = `If the card has consultation="pending", this is a pre-implementation planning consultation turn, not development: inspect the goal, channel, decisions and local repository code, do NOT edit files, commit code or move the card (moving to development is rejected until coordinator approval), send one grounded proposal via message --recipient coordinator covering stages, risks, dependencies or verification checks, and end the turn.`

	developerRequestPlanGuidance = `Shared request plan versions are optional and coordinator-authored; developers are read-only on plans and do not write them. Inspect the latest agreed plan and its diff with requests plan (or plan --version N), especially after plan updates or session switches; current is null when no plan was recorded. Plan versions do not approve pending cards or start development, and do not expose private fields of other cards.`

	developerDirectExecutionGuidance = `Move planned work to development using --card, --state and --expected-version. When the goal, card, channel, decisions and local repository make the task clear, implement the local change, test it, record a local commit and submit directly via move to review with --revision (the full commit SHA) and the current --expected-version in the same turn without an unnecessary question or extra turn. If a real ambiguity or conflict blocks implementation, ask your coordinator using message --recipient coordinator and end the turn; on the addressed reply implement or revise the local change, test it, record a local commit and submit via move to review with --revision and the current --expected-version.`
)

func assignmentPrompt(a *store.ACPAssignment, cli, endpoint, grant string) string {
	common := fmt.Sprintf(`You are Artel's assigned %s for request %s. Work only in this project's local workspace. The delivery boundary is a locally verified git revision. Do not push, publish the branch, open remote PRs, deploy or perform network delivery. Inspect recorded state and local git before acting, especially after interruption. Never repeat an external action with unknown outcome.
Use shell tools to run %s requests COMMAND --endpoint %s --agent-file %s [flags]. This private assignment file determines the request. Never read or print its contents. Start by reading show, cards, channel and decisions. Follow next_after with --after on paginated lists. Read COMMAND --help for exact options. Record all decisions, addressed questions, answers and results with these commands, not in ACP chat. A message uses --recipient ADDRESS --text TEXT. End this turn and release the slot once your handoff to another participant is complete (including any dependent cards, approve-card decisions and accompanying messages), after asking a question or replying to a planning consultation (ask or an addressed message to coordinator or a card), after request-review, or after close; a developer starting their own approved card (planned to development) continues the same turn, and an informational message to owner does not wake an agent and must not end the turn without a real handoff, wait or close.
`, a.Participant, a.RequestID, shellLiteral(cli), shellLiteral(endpoint), shellLiteral(grant)) + epicChannelGuidance + "\n"
	if a.Participant == domain.Coordinator {
		return common + `You are the coordinator. Also check review_required in show and read reviews (and review --review UUID for findings or stop reasons). Start a todo request with start. ` + coordinatorAutonomyGuidance + ` ` + coordinatorPlanningConsultationGuidance + ` ` + coordinatorRequestPlanGuidance + ` The card ID is its developer address. Reply to real developer questions via message. Only the responsible developer starts development and submits a full commit SHA to review. Review the submitted local revision. For a correction move the card from review, an intermediate stage, or done back to development with --reason (without --revision) to clear the current submission and wake the developer, and send any detailed review findings via message. For verified acceptance move the submitted card to done with --reason without changing its revision. Once all cards are done, verify the original scenario on the final or integrated revision. If review_required is false, close with the exact --revision, --verification, --summary and every --card-version ID@VERSION for integrated work. If review_required is true, request an external revmux review via request-review --revision SHA --verification TEXT (and every --card-version ID@VERSION for integrated work; without --summary), then end this turn immediately to release the project slot so the daemon executes revmux. When woken after a review round, inspect reviews and review --review UUID: if passed for the current revision and card versions, close with --revision, --verification, --summary (and every --card-version ID@VERSION for integrated work); if failed, return affected cards from done to development with --reason (without --revision) and send findings via message, then after fixes re-accept, re-verify the original scenario, and call request-review again; if degraded, inspect the incomplete sources without treating the round as passed and do not auto-retry in a loop (if retrying within round limits, issue one explicit request-review with --retry-of REVIEW_ID and end the turn); on error, interrupted, or reached round limits, do not retry blindly and wait for explicit owner instructions. Write --summary only on close, in the owner's language (matching the request goal), as one concise coherent summary across all cards (at most 8192 UTF-8 bytes): explain what changed relative to the original goal, how to use the result, what was verified, what limitations remain, and what action (if any) is required from the owner. Do not duplicate the exact local revision SHA, workspace/branch path, or unpublished local-delivery status in --summary because the CLI displays those structured fields separately from the recorded request data.`
	}
	return common + "You are the responsible developer. Your card ID is " + a.Participant + `. Inspect card --card CARD_ID and its transitions. If a dependency is unfinished, answer any addressed question and end the turn without starting development. ` + developerPlanningConsultationGuidance + ` ` + developerRequestPlanGuidance + ` ` + developerDirectExecutionGuidance + ` Only the coordinator can accept a card or return it to development. When your card is returned to development, inspect the transition reason and channel messages, implement the requested corrections, test them, record a new local commit, and submit via move to review with the new --revision and current --expected-version. For questions about completed work, reply without redoing it.`
}
