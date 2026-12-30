// arteld is the local Artel API daemon.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/callbacks"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/observerapi"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/version"
)

const arteldUsageText = `Usage: arteld [flags] | --help | --version

Local Artel daemon owning SQLite state, isolated Git worktrees, and ACP workers.

Flags:
  --data-dir PATH           private data directory (default: $XDG_DATA_HOME/artel/v2)
  --token-file PATH         private owner credential file (default: $XDG_CONFIG_HOME/artel/local-owner.token)
  --listen ADDR             numeric loopback listen address (default: 127.0.0.1:7331)
  --acp-config PATH         opt-in private project ACP profiles configuration
  --agy-auto-request UUID   opt in to sandboxed agy auto mode for one legacy request UUID
  --observer-socket PATH    opt-in private observer Unix socket
  --help, -h                show this help and exit
  --version                 show version and exit`

type daemonOptions struct {
	paths                          local.Paths
	agyAutoRequest                 string
	address, acpPath, observerPath string
}

func parseDaemonOptions(args []string, out, errOut io.Writer) (opts daemonOptions, handled bool, code int) {
	if len(args) == 1 {
		switch args[0] {
		case "--help", "-h":
			_, _ = fmt.Fprintln(out, arteldUsageText)
			return daemonOptions{}, true, 0
		case "--version":
			_, _ = fmt.Fprintln(out, "arteld "+version.Release)
			return daemonOptions{}, true, 0
		}
	}
	flags := flag.NewFlagSet("arteld", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	data := flags.String("data-dir", "", "private data directory")
	tokenPath := flags.String("token-file", "", "private owner credential file")
	address := flags.String("listen", "127.0.0.1:7331", "numeric loopback address")
	acpPath := flags.String("acp-config", "", "opt-in private project ACP profiles")
	agyAuto := flags.String("agy-auto-request", "", "opt in to sandboxed agy auto mode for one legacy request UUID")
	observerPath := flags.String("observer-socket", "", "opt-in private observer Unix socket")
	if err := flags.Parse(args); err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld: invalid arguments")
		return daemonOptions{}, true, 2
	}
	if flags.NArg() != 0 {
		_, _ = fmt.Fprintln(errOut, "arteld: invalid arguments")
		return daemonOptions{}, true, 2
	}
	if *agyAuto != "" {
		if id, err := uuid.Parse(*agyAuto); err != nil || id.String() != *agyAuto || *acpPath == "" {
			_, _ = fmt.Fprintln(errOut, "arteld: --agy-auto-request requires a canonical request UUID and --acp-config")
			return daemonOptions{}, true, 2
		}
	}
	if err := local.ListenAddress(*address); err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld:", err)
		return daemonOptions{}, true, 1
	}
	paths, err := local.Resolve(*data, *tokenPath)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld:", err)
		return daemonOptions{}, true, 1
	}
	return daemonOptions{paths: paths, agyAutoRequest: *agyAuto, address: *address, acpPath: *acpPath, observerPath: *observerPath}, false, 0
}

func serveInScope(ctx context.Context, args []string, out, errOut io.Writer, scope daemonScope, callbackClients *domain.CallbackClientRegistry) int {
	if callbackClients == nil {
		callbackClients = callbacks.DefaultRegistry().Clients()
	}
	opts, handled, code := parseDaemonOptions(args, out, errOut)
	if handled {
		return code
	}
	var baseConfig acp.Config
	if opts.acpPath != "" {
		var err error
		baseConfig, err = acp.ReadConfig(opts.acpPath)
		if err != nil {
			_, _ = fmt.Fprintln(errOut, "arteld:", err)
			return 1
		}
	}
	resources, err := reserveDaemon(ctx, opts.paths, opts.address, scope)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld:", err)
		return 1
	}
	defer resources.close()
	ctx, cancel := context.WithCancelCause(ctx)
	checkLocks, stopMonitoring := watchDaemonLocks(ctx, cancel, resources.locks)
	defer stopMonitoring()
	if err = checkLocks(); err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld:", err)
		return 1
	}
	token, err := local.InitToken(opts.paths.TokenFile)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld:", err)
		return 1
	}
	database, err := store.OpenWithCallbackClients(ctx, filepath.Join(opts.paths.DataDir, "artel.sqlite"), callbackClients)
	if err != nil {
		if errors.Is(err, store.ErrIncompatibleLegacyEpicData) {
			_, _ = fmt.Fprintln(errOut, "arteld:", err)
			return 1
		}
		_, _ = fmt.Fprintln(errOut, "arteld: cannot initialize database")
		return 1
	}
	defer func() { _ = database.Close() }()
	instance, err := database.RequestInstance(ctx)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld: cannot initialize database")
		return 1
	}
	runtime, err := app.NewACPRuntime(ctx, database, opts.paths, instance, opts.acpPath != "", baseConfig, checkLocks, resources.ownerDir)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld: cannot initialize ACP project bindings")
		return 1
	}
	return runResolvedDaemon(ctx, opts, resources, database, instance, token, runtime, checkLocks, cancel, out, errOut)
}

func runResolvedDaemon(
	ctx context.Context,
	opts daemonOptions,
	resources daemonResources,
	database *store.Store,
	instance, token string,
	runtime *app.ACPRuntime,
	checkLocks func() error,
	cancel context.CancelCauseFunc,
	out, errOut io.Writer,
) int {
	listener := resources.listener
	initialSnap := runtime.Snapshot()
	workspaces := app.NewRequestWorkspacesWithRuntime(database, opts.paths.DataDir, runtime)
	cleanupLock, err := reconcileStartupACP(ctx, opts.paths.DataDir, database, workspaces, opts.acpPath != "", initialSnap.ServicedReviews, initialSnap.ServicedAcceptanceChecks, initialSnap.ServicedResearch, app.ProjectReviewMaxRoundsMap(initialSnap))
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld:", startupACPError(err))
		return 1
	}
	if cleanupLock != nil {
		defer func() { _ = cleanupLock.Close() }()
	}
	if err = workspaces.RecoverInterruptedWorktreeCleanups(ctx); err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld: cannot reconcile interrupted worktree cleanups")
		return 1
	}
	readiness := app.NewProjectReadinessWithRuntime(database, opts.paths, instance, runtime)
	projectAttachment := app.NewProjectAttachmentService(database, runtime, readiness, opts.paths, instance, checkLocks)
	projectSmoke := app.NewProjectSmokeService(database, runtime, cleanupLock)
	record, tlsConfig, err := local.NewDaemonTLS(listener.Addr().String(), instance)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld: cannot initialize daemon identity")
		return 1
	}
	publish := func() error {
		if checkErr := checkLocks(); checkErr != nil {
			return checkErr
		}
		return local.PublishDaemonRecord(resources.ownerDir, resources.locks[0], record)
	}
	var done chan error
	claimActivity := app.NewACPClaimActivityTracker()
	startWorkers := func() {
		if opts.acpPath == "" {
			return
		}
		done = make(chan error, 1)
		workers := app.ACPWorkers{AgyAutoRequest: opts.agyAutoRequest, Runtime: runtime, Database: database, Paths: opts.paths, OwnerToken: token, Endpoint: record.Endpoint, Daemon: &record, CleanupLock: cleanupLock, Workspaces: workspaces, ClaimActivity: claimActivity, CheckAdmission: checkLocks}
		go func() { e := workers.Run(ctx); done <- e; cancel(e) }()
	}
	var deliveryGroupOpts []app.DeliveryGroupServiceOption
	var mergeTrainOpts []app.MergeTrainServiceOption
	mergeTrainOpts = append(mergeTrainOpts, app.WithMergeTrainCheckAdmission(checkLocks))
	if opts.acpPath != "" {
		checkRunner := app.NewDeliveryUnitCheckRunnerFromRuntime(database, runtime).WithCleanupLock(cleanupLock)
		deliveryGroupOpts = append(deliveryGroupOpts, app.WithDeliveryUnitCheckRunner(checkRunner))
		mergeTrainOpts = append(mergeTrainOpts,
			app.WithMergeTrainRuntime(runtime),
			app.WithMergeTrainCheckRunner(checkRunner),
			app.WithMergeTrainReviewRunner(app.NewTrustedMergeTrainReviewRunner(database, runtime, opts.paths, cleanupLock, checkLocks)),
		)
	}
	deliveryGroups := app.NewDeliveryGroupService(database, workspaces, deliveryGroupOpts...)
	mergeTrain := app.NewMergeTrainService(database, workspaces, mergeTrainOpts...)
	var mtDone chan error
	startAllWorkers := func() {
		startWorkers()
		if opts.acpPath == "" {
			return
		}
		mtDone = make(chan error, 1)
		go func() {
			e := mergeTrain.Run(ctx)
			mtDone <- e
			if e != nil {
				cancel(e)
			}
		}()
	}
	err = serveListeners(ctx, listener, record, tlsConfig, database, runtime, workspaces, readiness, projectAttachment, projectSmoke, deliveryGroups, mergeTrain, claimActivity, token, opts.observerPath, out, checkLocks, publish, startAllWorkers)
	cancel(nil)
	var workerErr error
	if done != nil {
		workerErr = <-done
	}
	if mtDone != nil {
		if mtErr := <-mtDone; mtErr != nil {
			if errors.Is(mtErr, acp.ErrCleanupPending) {
				workerErr = mtErr
			} else if !errors.Is(mtErr, context.Canceled) && workerErr == nil {
				workerErr = mtErr
			}
		}
	}
	if errors.Is(context.Cause(ctx), errDaemonLockLost) {
		_, _ = fmt.Fprintln(errOut, "arteld:", errDaemonLockLost)
		return 1
	}
	if workerErr != nil {
		_, _ = fmt.Fprintln(errOut, "arteld:", startupACPError(workerErr))
		return 1
	}
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld: local API, discovery or observer socket unavailable")
		return 1
	}
	return 0
}

func reconcileStartupACP(ctx context.Context, dataDir string, database *store.Store, workspaces *app.RequestWorkspaces, keepLock bool, servicedReviews, servicedChecks, servicedResearch map[string]bool, reviewMaxRounds map[string]int) (*os.File, error) {
	cleanupLock, err := acp.AcquireCleanupLock(ctx, dataDir)
	if err != nil {
		return nil, err
	}
	if workspaces != nil {
		if err = workspaces.RecoverCandidateCommits(ctx); err != nil {
			_ = cleanupLock.Close()
			return nil, err
		}
	}
	if err = database.RecoverTechOps(ctx); err != nil {
		_ = cleanupLock.Close()
		return nil, err
	}
	if err = database.RecoverACPWithReviewMaxRounds(ctx, reviewMaxRounds); err != nil {
		_ = cleanupLock.Close()
		return nil, err
	}
	if err = database.RecoverProjectSmokeRuns(ctx); err != nil {
		_ = cleanupLock.Close()
		return nil, err
	}
	if err = database.ReconcileUnservicedReviewsWithMaxRounds(ctx, servicedReviews, reviewMaxRounds); err != nil {
		_ = cleanupLock.Close()
		return nil, err
	}
	if err = database.ReconcileUnservicedAcceptanceChecks(ctx, servicedChecks); err != nil {
		_ = cleanupLock.Close()
		return nil, err
	}
	if err = database.ReconcileUnservicedTechOps(ctx, servicedChecks, servicedReviews); err != nil {
		_ = cleanupLock.Close()
		return nil, err
	}
	if err = database.ReconcileUnservicedRequestResearch(ctx, servicedResearch); err != nil {
		_ = cleanupLock.Close()
		return nil, err
	}
	if !keepLock {
		if err = cleanupLock.Close(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	return cleanupLock, nil
}

func startupACPError(err error) string {
	if errors.Is(err, acp.ErrCleanupPending) {
		return err.Error()
	}
	return "ACP assignment storage unavailable"
}

func guardAdmission(check func() error, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if check() != nil {
			api.Error(w, http.StatusServiceUnavailable, "daemon_unavailable", "daemon is shutting down")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func serveListeners(ctx context.Context, listener net.Listener, record local.DaemonRecord, tlsConfig *tls.Config, database *store.Store, runtime *app.ACPRuntime, workspaces *app.RequestWorkspaces, readiness *app.ProjectReadiness, projectAttachment *app.ProjectAttachmentService, projectSmoke *app.ProjectSmokeService, deliveryGroups *app.DeliveryGroupService, mergeTrain *app.MergeTrainService, claimActivity *app.ACPClaimActivityTracker, token, observerPath string, out io.Writer, checkLocks, publish func() error, startWorkers func()) error {
	var err error
	var observerServer *http.Server
	var observerListener *local.ObserverSocket
	baseContext := func(net.Listener) context.Context { return ctx }
	if observerPath != "" {
		observerListener, err = local.ListenObserver(observerPath)
		if err != nil {
			return err
		}
		defer func() { _ = observerListener.Close() }()
		observerServer = &http.Server{BaseContext: baseContext, Handler: guardAdmission(checkLocks, observerapi.New(database)), ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 16 * 1024}
	}
	if deliveryGroups == nil {
		deliveryGroups = app.NewDeliveryGroupService(database, workspaces)
	}
	if mergeTrain == nil {
		mergeTrain = app.NewMergeTrainService(database, workspaces)
	}
	handler := api.Protect(token, listener.Addr().String(), api.New(ctx, database, api.WithACPRuntime(runtime), api.WithRequestWorkspaces(workspaces), api.WithProjectReadiness(readiness), api.WithProjectAttachment(projectAttachment), api.WithProjectSmoke(projectSmoke), api.WithDeliveryGroups(deliveryGroups), api.WithMergeTrain(mergeTrain), api.WithClaimActivity(claimActivity)), record)
	server := &http.Server{BaseContext: baseContext, TLSConfig: tlsConfig, Handler: guardAdmission(checkLocks, handler), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 * 1024}
	if err = publish(); err != nil {
		return err
	}
	observerDone := make(chan error, 1)
	if observerServer != nil {
		go func() {
			e := observerServer.Serve(observerListener)
			observerDone <- e
			if e != nil && !errors.Is(e, http.ErrServerClosed) {
				_ = server.Close()
			}
		}()
	}
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if observerServer != nil {
				if e := observerServer.Shutdown(shutdown); e != nil {
					_ = observerServer.Close()
				}
			}
			if shutdownErr := server.Shutdown(shutdown); shutdownErr != nil {
				_ = server.Close()
			}
		case <-done:
		}
	}()
	_, _ = fmt.Fprintln(out, "arteld: listening", listener.Addr().String())
	startWorkers()
	err = server.ServeTLS(listener, "", "")
	close(done)
	<-stopped
	if observerServer != nil {
		_ = observerServer.Close()
		e := <-observerDone
		if e != nil && !errors.Is(e, http.ErrServerClosed) {
			err = e
		}
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func main() {
	acp.SupervisorEntrypoint()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := serveInScope(ctx, os.Args[1:], os.Stdout, os.Stderr, daemonScope{legacyAddress: legacyAddress}, nil)
	stop()
	os.Exit(code)
}
