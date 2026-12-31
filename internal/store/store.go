// Package store owns SQLite. Every mutation, audit event and receipt shares one
// immediate transaction; no optimistic check is performed outside that transaction.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	_ "modernc.org/sqlite" // SQLite driver.
)

//go:embed schema.sql
var schema string

//go:embed observer_schema.sql
var observerSchema string

//go:embed delivery_schema.sql
var deliverySchema string

//go:embed questions_schema.sql
var questionsSchema string

//go:embed results_schema.sql
var resultsSchema string

//go:embed current_reviews_schema.sql
var currentReviewsSchema string

//go:embed requests_schema.sql
var requestsSchema string

//go:embed acp_schema.sql
var acpSchema string

//go:embed acp_turns_schema.sql
var acpTurnsSchema string

//go:embed metrics_schema.sql
var metricsSchema string

//go:embed request_workspaces_schema.sql
var requestWorkspacesSchema string

//go:embed request_reviews_schema.sql
var requestReviewsSchema string

//go:embed request_events_schema.sql
var requestEventsSchema string

//go:embed request_notifications_schema.sql
var requestNotificationsSchema string

//go:embed block_reactions_schema.sql
var blockReactionsSchema string

//go:embed request_callbacks_schema.sql
var requestCallbacksSchema string

//go:embed delivery_policy_schema.sql
var deliveryPolicySchema string

//go:embed delivery_groups_schema.sql
var deliveryGroupsSchema string

//go:embed overview_indexes_schema.sql
var overviewIndexesSchema string

//go:embed request_review_metrics_schema.sql
var requestReviewMetricsSchema string

//go:embed request_external_completions_schema.sql
var requestExternalCompletionsSchema string

//go:embed epic_channel_schema.sql
var epicChannelSchema string

//go:embed request_plans_schema.sql
var requestPlansSchema string

//go:embed epic_goals_schema.sql
var epicGoalsSchema string

//go:embed epic_research_schema.sql
var epicResearchSchema string

//go:embed project_acp_bindings_schema.sql
var projectACPBindingsSchema string

//go:embed legacy_epic_archive_schema.sql
var legacyEpicArchiveSchema string

//go:embed flow_schema.sql
var flowSchema string

//go:embed acp_handoff_schema.sql
var acpHandoffSchema string

//go:embed acceptance_checks_schema.sql
var acceptanceChecksSchema string

//go:embed v40_schema.sql
var v40Schema string

//go:embed v41_schema.sql
var v41Schema string

//go:embed v42_schema.sql
var v42Schema string

//go:embed v43_schema.sql
var v43Schema string

//go:embed v44_schema.sql
var v44Schema string

//go:embed v45_schema.sql
var v45Schema string

//go:embed v46_schema.sql
var v46Schema string

//go:embed v47_schema.sql
var v47Schema string

//go:embed v48_schema.sql
var v48Schema string

//go:embed v49_schema.sql
var v49Schema string

const schemaVersion = 49

type Store struct {
	db                  *sql.DB
	dataDir             string
	observerMu          sync.Mutex
	observerClock       func() time.Time
	observerSeen        map[string]time.Time
	deliveryMu          sync.Mutex
	deliveryReadyMu     sync.Mutex
	deliveryReady       map[string]time.Time
	acpMu               sync.Mutex
	acpClock            func() time.Time
	acpRetryPolicy      ACPSetupRetryPolicy
	acpClaimRepos       map[string]string
	deliveryPolicyMu    sync.Mutex
	deliveryPolicyLocks map[string]chan struct{}
	callbackClientsMu   sync.RWMutex
	callbackClients     *domain.CallbackClientRegistry
	flowSnapshotKey     []byte
}

type Snapshot struct {
	InstanceID string              `json:"instance_id"`
	EventSeq   int64               `json:"event_seq"`
	Projects   []domain.Project    `json:"projects"`
	Tasks      []domain.Task       `json:"tasks"`
	Queues     map[string][]string `json:"queues"`
	// currentResults is transactional input for transition CAS only. It is not
	// part of the public snapshot and ordinary task persistence cannot edit it.
	currentResults map[string]string
}

func (s Snapshot) CurrentResultID(taskID string) (string, bool) {
	id, ok := s.currentResults[taskID]
	return id, ok
}

type Change struct {
	Object string         `json:"object"`
	ID     string         `json:"id"`
	Before map[string]any `json:"before"`
	After  map[string]any `json:"after"`
}

type Event struct {
	Seq       int64    `json:"seq"`
	Action    string   `json:"action"`
	ProjectID string   `json:"project_id"`
	TaskID    string   `json:"task_id,omitempty"`
	Source    string   `json:"source"`
	Timestamp string   `json:"timestamp"`
	Changes   []Change `json:"changes"`
}

type Result struct {
	Status int
	Body   []byte
}
type Mutation struct{ Key, Method, Path, Hash string }

func Open(ctx context.Context, path string) (*Store, error) {
	return OpenWithCallbackClients(ctx, path, nil)
}

// OpenWithCallbackClients opens the SQLite store configured with the given
// callback client registry before any migrations, recovery, or API operations.
// Passing nil uses domain.DefaultCallbackClientRegistry().
func OpenWithCallbackClients(ctx context.Context, path string, clients *domain.CallbackClientRegistry) (*Store, error) {
	return openSQLiteStore(ctx, path, clients, true)
}

func openSQLiteStore(ctx context.Context, path string, clients *domain.CallbackClientRegistry, allowFreshTemplate bool) (*Store, error) {
	if clients == nil {
		clients = domain.DefaultCallbackClientRegistry()
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("database path: %w", err)
	}
	createdNew, err := prepareFiles(absolute)
	if err != nil {
		return nil, err
	}
	usedTemplate := false
	removeNewDB := func() {
		if !createdNew {
			return
		}
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			_ = os.Remove(absolute + suffix)
		}
	}
	if createdNew && allowFreshTemplate && isFreshTemplateEnabled() {
		if err := populateFreshTemplateFile(ctx, absolute); err != nil {
			removeNewDB()
			return nil, err
		}
		usedTemplate = true
	}
	uri := url.URL{Scheme: "file", Path: absolute}
	query := uri.Query()
	for _, pragma := range []string{"foreign_keys(1)", "busy_timeout(5000)", "synchronous(FULL)"} {
		query.Add("_pragma", pragma)
	}
	query.Set("_txlock", "immediate")
	uri.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	snapKey := make([]byte, 32)
	if _, err := rand.Read(snapKey); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init flow snapshot key: %w", err)
	}
	s := &Store{
		db:                  db,
		dataDir:             filepath.Dir(absolute),
		observerClock:       time.Now,
		observerSeen:        make(map[string]time.Time),
		deliveryReady:       make(map[string]time.Time),
		acpClock:            time.Now,
		acpRetryPolicy:      DefaultACPSetupRetryPolicy(),
		deliveryPolicyLocks: make(map[string]chan struct{}),
		callbackClients:     clients,
		flowSnapshotKey:     snapKey,
	}
	if usedTemplate {
		if err := s.initClonedFreshDB(ctx); err != nil {
			_ = db.Close()
			removeNewDB()
			return nil, err
		}
	} else if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	// Do not change a foreign database's journal format before schema validation.
	var journal string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journal); err != nil || journal != "wal" {
		_ = db.Close()
		return nil, errors.New("cannot enable database WAL")
	}
	return s, nil
}

// prepareFiles refuses symlinks/special files, including SQLite sidecars. The
// daemon's private, locked data directory protects these names during its life.
// createdNew is true only when the main database file was newly created by
// O_CREATE|O_EXCL and no sidecars existed beforehand.
func prepareFiles(path string) (bool, error) {
	hadSidecar := false
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		info, err := os.Lstat(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return false, errors.New("unsafe database file")
		}
		if suffix != "" {
			hadSidecar = true
		}
	}
	// #nosec G304 -- Explicit daemon-owned database path; exclusive creation cannot follow a symlink.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, errors.New("cannot create database file")
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	return !hadSidecar, nil
}

func (s *Store) Close() error { return s.db.Close() }

// DataDir returns the canonical directory containing the SQLite database file.
func (s *Store) DataDir() string { return s.dataDir }

func requireSchemaQueries(ctx context.Context, tx *sql.Tx, queries []string, message string) error {
	for _, query := range queries {
		rows, err := tx.QueryContext(ctx, query)
		if err != nil {
			return errors.New(message)
		}
		_ = rows.Close()
	}
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	needsFKOff, err := s.needsV15NotificationMigration(ctx)
	if err != nil {
		return err
	}
	if needsFKOff {
		if _, err := s.db.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
			return fmt.Errorf("disable foreign keys for v16 migration: %w", err)
		}
		defer func() {
			_, _ = s.db.ExecContext(ctx, "PRAGMA foreign_keys=ON")
		}()
	}
	if err := s.migrateTx(ctx); err != nil {
		return err
	}
	if needsFKOff {
		if _, err := s.db.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
			return fmt.Errorf("re-enable foreign keys: %w", err)
		}
		var fk int
		if err := s.db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
			return errors.New("failed to restore foreign keys after migration")
		}
	}
	return nil
}

func (s *Store) needsV15NotificationMigration(ctx context.Context) (bool, error) {
	var version, applicationID int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return false, err
	}
	if err := s.db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&applicationID); err != nil {
		return false, err
	}
	if applicationID != 1095914546 {
		return false, nil
	}
	return version == 15 || (version >= 12 && version < 40), nil
}

func (s *Store) migrateTx(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == 0 {
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name NOT LIKE 'sqlite_%'").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return errors.New("unrecognized database schema")
		}
		if _, err := tx.ExecContext(ctx, schema); err != nil {
			return fmt.Errorf("create schema: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO metadata(id,instance_id) VALUES(1,?)", uuid.NewV4().String()); err != nil {
			return err
		}
	} else if version < 1 || version > schemaVersion {
		return errors.New("unsupported database schema version")
	}
	var applicationID int
	if err := tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&applicationID); err != nil {
		return err
	}
	if applicationID != 1095914546 {
		return errors.New("unrecognized database application")
	}
	var instance string
	if err := tx.QueryRowContext(ctx, "SELECT instance_id FROM metadata WHERE id=1").Scan(&instance); err != nil {
		return errors.New("invalid database metadata")
	}
	if _, err := uuid.Parse(instance); err != nil {
		return errors.New("invalid database identity")
	}
	// Verify required tables/columns even when a foreign database claims our version.
	if err := requireSchemaQueries(ctx, tx, []string{
		"SELECT id,root_path,archived,record FROM projects LIMIT 0",
		"SELECT id,project_id,state,record FROM tasks LIMIT 0",
		"SELECT project_id,position,task_id FROM queue_entries LIMIT 0",
		"SELECT seq,action,project_id,task_id,source,timestamp,changes FROM events LIMIT 0",
		"SELECT key,method,path,payload_hash,status,body FROM mutation_receipts LIMIT 0",
	}, "invalid database schema"); err != nil {
		return err
	}
	if version < 2 {
		if _, err := tx.ExecContext(ctx, observerSchema); err != nil {
			return fmt.Errorf("upgrade observer schema: %w", err)
		}
	}
	if err := migrateDeliverySchemas(ctx, tx, version); err != nil {
		return err
	}
	if err := migrateResultsSchema(ctx, tx, version); err != nil {
		return err
	}
	if err := requireSchemaQueries(ctx, tx, []string{
		"SELECT id,verifier,record FROM observers LIMIT 0",
		"SELECT observer_id,runtime_id,retired FROM observer_identities LIMIT 0",
		"SELECT observer_id,runtime_id,record FROM observer_runtimes LIMIT 0",
		"SELECT principal,key,request_hash,result FROM observer_receipts LIMIT 0",
		"SELECT seq,observer_id,action,timestamp FROM observer_audit LIMIT 0",
	}, "invalid observer schema"); err != nil {
		return err
	}
	return commitAfterSchemaCheck(ctx, tx, version)
}

func migrateResultsSchema(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 5 {
		if _, err := tx.ExecContext(ctx, resultsSchema); err != nil {
			return fmt.Errorf("upgrade task results schema: %w", err)
		}
	}
	if version < 6 {
		if _, err := tx.ExecContext(ctx, currentReviewsSchema); err != nil {
			return fmt.Errorf("upgrade current reviews schema: %w", err)
		}
	}
	return nil
}

func migrateDeliverySchemas(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 3 {
		if _, err := tx.ExecContext(ctx, deliverySchema); err != nil {
			return fmt.Errorf("upgrade delivery schema: %w", err)
		}
	}
	if version < 4 {
		if _, err := tx.ExecContext(ctx, questionsSchema); err != nil {
			return fmt.Errorf("upgrade owner questions schema: %w", err)
		}
	}
	return nil
}

func migrateMetrics(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 11 {
		cols := []struct {
			table, column, ddl string
		}{
			{"work_requests", "started_at", "ALTER TABLE work_requests ADD COLUMN started_at TEXT"},
			{"request_cards", "created_at", "ALTER TABLE request_cards ADD COLUMN created_at TEXT"},
			{"request_channel", "released_block", "ALTER TABLE request_channel ADD COLUMN released_block INTEGER NOT NULL DEFAULT 0 CHECK(released_block IN (0,1))"},
		}
		for _, c := range cols {
			ok, err := hasColumn(ctx, tx, c.table, c.column)
			if err != nil {
				return fmt.Errorf("check metrics column %s.%s: %w", c.table, c.column, err)
			}
			if !ok {
				if _, err := tx.ExecContext(ctx, c.ddl); err != nil {
					return fmt.Errorf("add metrics column %s.%s: %w", c.table, c.column, err)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, metricsSchema); err != nil {
			return fmt.Errorf("upgrade metrics schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT id,project_id,record,started_at FROM work_requests LIMIT 0",
		"SELECT request_id,id,record,created_at FROM request_cards LIMIT 0",
		"SELECT request_id,id,record,released_block FROM request_channel LIMIT 0",
	}, "invalid metrics schema")
}

func commitAfterSchemaCheck(ctx context.Context, tx *sql.Tx, version int) error {
	if version >= 34 {
		if err := requireLegacyEpicSchemaTx(ctx, tx, version); err != nil {
			return err
		}
	}
	steps := []func(context.Context, *sql.Tx, int) error{
		migrateRequests,
		migrateACP,
		migrateMetrics,
		migrateRequestWorkspaces,
		migrateRequestReviews,
		migrateRequestEvents,
		migrateRequestNotifications,
		migrateACPRecovery,
		migrateBlockReactions,
		// Both sets of tables belong to v19. The delivery schema advances
		// user_version after the callback tables are in the same transaction.
		migrateRequestCallbacks,
		migrateDeliveryPolicy,
		migrateDeliveryGroups,
		// Both changes belong to v21. The metrics schema advances user_version
		// only after the overview indexes have been installed in this transaction.
		migrateOverviewIndexes,
		migrateRequestReviewMetrics,
		migrateACPModelOptionRecovery,
		migrateRequestExternalCompletions,
		migrateACPClaudeAdapter,
		migrateRequestTransitionDependsOn,
		migrateEpicChannel,
		migrateRequestPlans,
		migrateEpicGoals,
		migrateExternalRequestClosure,
		migrateEpicResearch,
		migrateACPActivity,
		migrateProjectACPBindings,
		migrateReservedV34,
		migrateLegacyEpicRemoval,
		migrateReviewFlowV36,
		migrateFlowV37,
		migrateACPHandoffV38,
		migrateAcceptanceChecksV39,
		migrateContinuationsAndCleanupV40,
		migrateRequestPlanApprovalV41,
		migrateMergeTrainV42,
		migrateV43,
		migrateV44,
		migrateV45,
		migrateV46,
		migrateV47,
		migrateV48,
		migrateV49,
	}
	for _, step := range steps {
		if err := step(ctx, tx, version); err != nil {
			return err
		}
	}
	if err := requireSchemaQueries(ctx, tx, []string{
		"SELECT id,verifier,record FROM delivery_bindings LIMIT 0",
		"SELECT seq,id,task_id,binding_id,receipt_key,blocked,record FROM delivery_messages LIMIT 0",
		"SELECT attempt_id,message_seq,binding_id,writer_id,state,record FROM delivery_attempts LIMIT 0",
		"SELECT principal,key,request_hash,result FROM delivery_receipts LIMIT 0",
		"SELECT seq,id,task_id,binding_id,status,answer_message_id,record FROM owner_questions LIMIT 0",
	}, "invalid delivery schema"); err != nil {
		return err
	}
	if err := requireSchemaQueries(ctx, tx, []string{
		"SELECT id,task_id,repo,base_sha,head_sha,record FROM task_results LIMIT 0",
		"SELECT task_id,result_id FROM current_task_results LIMIT 0",
		"SELECT id,task_id,result_id,repo,revmux_task,run,payload_hash,record FROM task_reviews LIMIT 0",
	}, "invalid task results schema"); err != nil {
		return err
	}
	return tx.Commit()
}

// Reserve schema version 34 inside the shared migration transaction without
// creating extra tables, preserving existing v34 databases and data.
func migrateReservedV34(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 34 {
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=34;"); err != nil {
			return fmt.Errorf("reserve schema version 34: %w", err)
		}
	}
	return nil
}

// Advance schema version to 36 inside the shared migration transaction after
// v35 legacy-epic checks, without creating tables or rewriting v35 records, so
// pre-v36 binaries fail closed before mutating or scheduling review-flow state.
func migrateReviewFlowV36(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 36 {
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=36;"); err != nil {
			return fmt.Errorf("advance schema to v36: %w", err)
		}
	}
	return nil
}

func (s *Store) Snapshot(ctx context.Context) (Snapshot, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Snapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()
	snap, err := load(ctx, tx)
	if err != nil {
		return Snapshot{}, err
	}
	return snap, tx.Commit()
}

// ListProjects returns all registered projects ordered by ID without loading
// tasks, queues, or other snapshot records.
func (s *Store) ListProjects(ctx context.Context) ([]domain.Project, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	hasReviewMode, err := hasColumn(ctx, tx, "projects", "review_mode")
	if err != nil {
		return nil, err
	}
	projects := []domain.Project{}
	if err := loadProjects(ctx, tx, hasReviewMode, &projects); err != nil {
		return nil, err
	}
	for i := range projects {
		projects[i].ReviewMode = projects[i].EffectiveReviewMode()
	}
	return projects, tx.Commit()
}

// Project loads a single registered project by canonical ID.
func (s *Store) Project(ctx context.Context, id string) (domain.Project, bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.Project{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	hasReviewMode, err := hasColumn(ctx, tx, "projects", "review_mode")
	if err != nil {
		return domain.Project{}, false, err
	}
	var data, reviewMode string
	if hasReviewMode {
		err = tx.QueryRowContext(ctx, "SELECT record, review_mode FROM projects WHERE id=?", id).Scan(&data, &reviewMode)
	} else {
		err = tx.QueryRowContext(ctx, "SELECT record FROM projects WHERE id=?", id).Scan(&data)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Project{}, false, tx.Commit()
	}
	if err != nil {
		return domain.Project{}, false, err
	}
	var p domain.Project
	if err := json.Unmarshal([]byte(data), &p); err != nil {
		return domain.Project{}, false, err
	}
	if p.ReviewMode == "" {
		if reviewMode == string(domain.ReviewModeRevmux) {
			p.ReviewMode = domain.ReviewModeRevmux
		} else {
			p.ReviewMode = domain.ReviewModeCoordinator
		}
	}
	p.ReviewMode = p.EffectiveReviewMode()
	return p, true, tx.Commit()
}

func load(ctx context.Context, tx *sql.Tx) (Snapshot, error) {
	snap := Snapshot{Projects: []domain.Project{}, Tasks: []domain.Task{}, Queues: map[string][]string{}, currentResults: map[string]string{}}
	if err := tx.QueryRowContext(ctx, "SELECT instance_id FROM metadata WHERE id=1").Scan(&snap.InstanceID); err != nil {
		return snap, err
	}
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(seq),0) FROM events").Scan(&snap.EventSeq); err != nil {
		return snap, err
	}
	hasReviewMode, err := hasColumn(ctx, tx, "projects", "review_mode")
	if err != nil {
		return snap, err
	}
	if err := loadProjects(ctx, tx, hasReviewMode, &snap.Projects); err != nil {
		return snap, err
	}
	if err := readRecords(ctx, tx, "SELECT record FROM tasks ORDER BY id", &snap.Tasks); err != nil {
		return snap, err
	}
	var resultTables int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name='current_task_results'").Scan(&resultTables); err != nil {
		return snap, err
	}
	if resultTables != 0 {
		rows, err := tx.QueryContext(ctx, "SELECT task_id,result_id FROM current_task_results")
		if err != nil {
			return snap, err
		}
		for rows.Next() {
			var taskID, resultID string
			if err := rows.Scan(&taskID, &resultID); err != nil {
				_ = rows.Close()
				return snap, err
			}
			snap.currentResults[taskID] = resultID
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return snap, err
		}
		if err := rows.Close(); err != nil {
			return snap, err
		}
	}
	for _, p := range snap.Projects {
		snap.Queues[p.ID] = []string{}
	}
	rows, err := tx.QueryContext(ctx, "SELECT project_id,task_id FROM queue_entries ORDER BY project_id,position")
	if err != nil {
		return snap, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p, t string
		if err := rows.Scan(&p, &t); err != nil {
			return snap, err
		}
		snap.Queues[p] = append(snap.Queues[p], t)
	}
	return snap, rows.Err()
}

func loadProjects(ctx context.Context, tx *sql.Tx, hasReviewMode bool, out *[]domain.Project) error {
	if !hasReviewMode {
		if err := readRecords(ctx, tx, "SELECT record FROM projects ORDER BY id", out); err != nil {
			return err
		}
		for i := range *out {
			(*out)[i].ReviewMode = (*out)[i].EffectiveReviewMode()
		}
		return nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT record, review_mode FROM projects ORDER BY id")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var data, reviewMode string
		if err := rows.Scan(&data, &reviewMode); err != nil {
			return err
		}
		var p domain.Project
		if err := json.Unmarshal([]byte(data), &p); err != nil {
			return err
		}
		if p.ReviewMode == "" {
			if reviewMode == string(domain.ReviewModeRevmux) {
				p.ReviewMode = domain.ReviewModeRevmux
			} else {
				p.ReviewMode = domain.ReviewModeCoordinator
			}
		}
		*out = append(*out, p)
	}
	return rows.Err()
}

func readRecords[T any](ctx context.Context, tx *sql.Tx, query string, out *[]T) error {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return err
		}
		var record T
		if err := json.Unmarshal([]byte(data), &record); err != nil {
			return err
		}
		*out = append(*out, record)
	}
	return rows.Err()
}

// Apply replays a receipt before invoking fn (including its version checks).
// fn must not do network I/O and may mutate only this transaction's snapshot.
func (s *Store) Apply(ctx context.Context, m Mutation, fn func(*Snapshot) (Result, *Event, error)) (Result, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var method, path, hash string
	var result Result
	err = tx.QueryRowContext(ctx, "SELECT method,path,payload_hash,status,body FROM mutation_receipts WHERE key=?", m.Key).Scan(&method, &path, &hash, &result.Status, &result.Body)
	if err == nil {
		if method != m.Method || path != m.Path || hash != m.Hash {
			return Result{}, domain.Conflict("idempotency key reused for a different request")
		}
		if result.Status == 0 {
			return Result{}, domain.Conflict("operation with this idempotency key is already in progress")
		}
		return result, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Result{}, err
	}
	snap, err := load(ctx, tx)
	if err != nil {
		return Result{}, err
	}
	priorRevmux := make(map[string]bool)
	for _, p := range snap.Projects {
		if p.EffectiveReviewMode() == domain.ReviewModeRevmux {
			priorRevmux[p.ID] = true
		}
	}
	result, event, err := fn(&snap)
	if err != nil {
		return Result{}, err
	}
	if event != nil {
		if err := validateReviewTransitionsTx(ctx, tx, priorRevmux, snap.Projects); err != nil {
			return Result{}, err
		}
		if err := persist(ctx, tx, snap, event.Timestamp); err != nil {
			return Result{}, err
		}
		changes, err := json.Marshal(event.Changes)
		if err != nil {
			return Result{}, err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO events(action,project_id,task_id,source,timestamp,changes) VALUES(?,?,?,'owner_manual',?,?)", event.Action, event.ProjectID, nullable(event.TaskID), event.Timestamp, string(changes))
		if err != nil {
			return Result{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,?,?,?,?,?)", m.Key, m.Method, m.Path, m.Hash, result.Status, result.Body); err != nil {
		return Result{}, err
	}
	return result, tx.Commit()
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func persistProjects(ctx context.Context, tx *sql.Tx, projects []domain.Project) error {
	hasReviewMode, err := hasColumn(ctx, tx, "projects", "review_mode")
	if err != nil {
		return err
	}
	hasCandCommits, err := hasTable(ctx, tx, "candidate_commit_intents")
	if err != nil {
		return err
	}
	for _, p := range projects {
		if p.Archived && hasCandCommits {
			var openCommit bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM candidate_commit_intents ci
 JOIN work_requests r ON r.id=ci.request_id
 WHERE r.project_id=? AND ci.status IN ('submitted','prepared')
)`, p.ID).Scan(&openCommit); err != nil {
				return err
			}
			if openCommit {
				return domain.Conflict("project has an open candidate commit intent; wait for completion before archiving")
			}
		}
		data, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if hasReviewMode {
			if _, err := tx.ExecContext(ctx, "INSERT INTO projects(id,root_path,archived,review_mode,record) VALUES(?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET root_path=excluded.root_path,archived=excluded.archived,review_mode=excluded.review_mode,record=excluded.record", p.ID, p.RootPath, p.Archived, string(p.EffectiveReviewMode()), string(data)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO projects(id,root_path,archived,record) VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET root_path=excluded.root_path,archived=excluded.archived,record=excluded.record", p.ID, p.RootPath, p.Archived, string(data)); err != nil {
			return err
		}
	}
	return nil
}

func persist(ctx context.Context, tx *sql.Tx, snap Snapshot, now string) error {
	if err := persistProjects(ctx, tx, snap.Projects); err != nil {
		return err
	}
	if err := failStaleQueuedBackgroundOperationsTx(ctx, tx, now); err != nil {
		return err
	}
	// Release the unique in_progress index before applying a possible state swap.
	// Other connections cannot observe this temporary state inside the transaction.
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET state='backlog' WHERE state='in_progress'"); err != nil {
		return err
	}
	for _, t := range snap.Tasks {
		data, err := json.Marshal(t)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO tasks(id,project_id,state,record) VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET state=excluded.state,record=excluded.record", t.ID, t.ProjectID, t.State, string(data)); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM queue_entries"); err != nil {
		return err
	}
	// In this domain transaction, close/archive permanently blocks undelivered
	// commissions and answers and closes unanswered questions. Observed answers
	// are left alone. Legacy fixtures may lack the v3/v4 tables.
	var deliveryTables int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name='delivery_messages'").Scan(&deliveryTables); err != nil {
		return err
	}
	if deliveryTables != 0 {
		if _, err := tx.ExecContext(ctx, "UPDATE delivery_messages SET blocked=1,block_reason='task_closed' WHERE blocked=0 AND NOT (COALESCE(json_extract(record,'$.kind'),'')='answer' AND json_extract(record,'$.status')='observed') AND task_id IN (SELECT id FROM tasks WHERE state IN ('done','cancelled'))"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE delivery_messages SET blocked=1,block_reason='project_archived' WHERE blocked=0 AND NOT (COALESCE(json_extract(record,'$.kind'),'')='answer' AND json_extract(record,'$.status')='observed') AND task_id IN (SELECT id FROM tasks WHERE project_id IN (SELECT id FROM projects WHERE archived=1))"); err != nil {
			return err
		}
	}
	var questionTables int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name='owner_questions'").Scan(&questionTables); err != nil {
		return err
	}
	if questionTables != 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE owner_questions SET status='closed',record=json_set(record,'$.status','closed')
			WHERE status='open' AND task_id IN (SELECT id FROM tasks WHERE state IN ('done','cancelled') OR project_id IN (SELECT id FROM projects WHERE archived=1))`); err != nil {
			return err
		}
	}
	for project, queue := range snap.Queues {
		for pos, task := range queue {
			if _, err := tx.ExecContext(ctx, "INSERT INTO queue_entries(project_id,position,task_id) VALUES(?,?,?)", project, pos, task); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) Events(ctx context.Context) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT seq,action,project_id,coalesce(task_id,''),source,timestamp,changes FROM events ORDER BY seq")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	events := []Event{}
	for rows.Next() {
		var e Event
		var changes string
		if err := rows.Scan(&e.Seq, &e.Action, &e.ProjectID, &e.TaskID, &e.Source, &e.Timestamp, &changes); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(changes), &e.Changes); err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, rows.Err()
}
