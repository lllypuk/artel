// arteld is the local Artel API daemon.
package main

import (
	"context"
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

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/callbacks"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/observerapi"
	"github.com/lllypuk/artel/internal/store"
)

func serve(ctx context.Context, args []string, out, errOut io.Writer) int {
	return serveWithCallbackClients(ctx, args, out, errOut, callbacks.DefaultRegistry().Clients())
}

func serveWithCallbackClients(ctx context.Context, args []string, out, errOut io.Writer, callbackClients *domain.CallbackClientRegistry) int {
	if callbackClients == nil {
		callbackClients = callbacks.DefaultRegistry().Clients()
	}
	flags := flag.NewFlagSet("arteld", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	data := flags.String("data-dir", "", "private data directory")
	tokenPath := flags.String("token-file", "", "private owner credential file")
	address := flags.String("listen", "127.0.0.1:7331", "numeric loopback address")
	acpPath := flags.String("acp-config", "", "opt-in private project ACP profiles")
	observerPath := flags.String("observer-socket", "", "opt-in private observer Unix socket")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		_, _ = fmt.Fprintln(errOut, "arteld: invalid arguments")
		return 2
	}
	var config acp.Config
	var servicedReviews map[string]bool
	var servicedCoordinators map[string]bool
	if *acpPath != "" {
		var err error
		config, err = acp.ReadConfig(*acpPath)
		if err != nil {
			_, _ = fmt.Fprintln(errOut, "arteld:", err)
			return 1
		}
		servicedReviews = app.ServicedReviewProjectsFromACP(config)
		servicedCoordinators = app.ServicedCoordinatorProjectsFromACP(config)
	}
	if err := local.ListenAddress(*address); err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld:", err)
		return 1
	}
	paths, err := local.Resolve(*data, *tokenPath)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld:", err)
		return 1
	}
	lock, err := local.Acquire(paths.DataDir)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld:", err)
		return 1
	}
	defer func() { _ = lock.Close() }()
	token, err := local.InitToken(paths.TokenFile)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld:", err)
		return 1
	}
	database, err := store.OpenWithCallbackClients(ctx, filepath.Join(paths.DataDir, "artel.sqlite"), callbackClients)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld: cannot initialize database")
		return 1
	}
	defer func() { _ = database.Close() }()
	instance, err := database.RequestInstance(ctx)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld: cannot initialize database")
		return 1
	}
	cleanupLock, err := reconcileStartupACP(ctx, paths.DataDir, database, *acpPath != "", servicedReviews, servicedCoordinators)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld:", startupACPError(err))
		return 1
	}
	if cleanupLock != nil {
		defer func() { _ = cleanupLock.Close() }()
	}
	forbidden := app.WorkspaceForbiddenRoots(paths, instance, config)
	workspaces := app.NewRequestWorkspaces(database, paths.DataDir, forbidden...)
	workspaces.SetReviewPolicies(app.ReviewPoliciesFromACP(config))
	readiness := app.NewProjectReadiness(database, paths, instance, *acpPath != "", config)
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", *address)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld: cannot bind local API")
		return 1
	}
	workerCtx, cancel := context.WithCancel(ctx)
	var done chan error
	startWorkers := func() {
		if *acpPath == "" {
			return
		}
		done = make(chan error, 1)
		workers := app.ACPWorkers{Config: config, Database: database, Paths: paths, OwnerToken: token, Endpoint: "http://" + listener.Addr().String(), CleanupLock: cleanupLock, Workspaces: workspaces}
		go func() { e := workers.Run(workerCtx); done <- e; cancel() }()
	}
	var deliveryGroupOpts []app.DeliveryGroupServiceOption
	if checkRunner := app.NewDeliveryUnitCheckRunnerFromACP(config); checkRunner != nil {
		deliveryGroupOpts = append(deliveryGroupOpts, app.WithDeliveryUnitCheckRunner(checkRunner))
	}
	deliveryGroups := app.NewDeliveryGroupService(database, workspaces, deliveryGroupOpts...)
	err = serveListeners(workerCtx, listener, database, workspaces, readiness, deliveryGroups, token, *observerPath, out, startWorkers)
	cancel()
	if done != nil {
		if workerErr := <-done; workerErr != nil {
			_, _ = fmt.Fprintln(errOut, "arteld:", startupACPError(workerErr))
			return 1
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteld: local API or observer socket unavailable")
		return 1
	}
	return 0
}

func reconcileStartupACP(ctx context.Context, dataDir string, database *store.Store, keepLock bool, servicedReviews, servicedCoordinators map[string]bool) (*os.File, error) {
	cleanupLock, err := acp.AcquireCleanupLock(ctx, dataDir)
	if err != nil {
		return nil, err
	}
	if err = database.RecoverACP(ctx); err != nil {
		_ = cleanupLock.Close()
		return nil, err
	}
	if err = database.ReconcileUnservicedReviews(ctx, servicedReviews); err != nil {
		_ = cleanupLock.Close()
		return nil, err
	}
	if err = database.ReconcileUnservicedEpicResearch(ctx, servicedCoordinators); err != nil {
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

func serveListeners(ctx context.Context, listener net.Listener, database *store.Store, workspaces *app.RequestWorkspaces, readiness *app.ProjectReadiness, deliveryGroups *app.DeliveryGroupService, token, observerPath string, out io.Writer, startWorkers func()) error {
	var err error
	var observerServer *http.Server
	var observerListener *local.ObserverSocket
	if observerPath != "" {
		observerListener, err = local.ListenObserver(observerPath)
		if err != nil {
			_ = listener.Close()
			return err
		}
		defer func() { _ = observerListener.Close() }()
		observerServer = &http.Server{Handler: observerapi.New(database), ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 16 * 1024}
	}
	if deliveryGroups == nil {
		deliveryGroups = app.NewDeliveryGroupService(database, workspaces)
	}
	server := &http.Server{Handler: api.Protect(token, listener.Addr().String(), api.New(ctx, database, api.WithRequestWorkspaces(workspaces), api.WithProjectReadiness(readiness), api.WithDeliveryGroups(deliveryGroups))), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 * 1024}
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
	err = server.Serve(listener)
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
	code := serve(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
