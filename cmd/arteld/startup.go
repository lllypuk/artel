package main

import (
	"context"
	"errors"
	"net"
	"os"
	"time"

	"github.com/lllypuk/artel/internal/local"
)

// legacyAddress is fixed in the normal binary. Test builds override
// main.legacyAddress and internal/local.ownerLockBase via linker flags so
// fixture daemons do not probe the host's legacy API address or acquire its
// owner lock; test processes must still run with private HOME and XDG
// directories so knownLegacyDirectories never probes or locks host legacy
// data directories.
var legacyAddress = "127.0.0.1:7331"

type daemonScope struct {
	lockBase, legacyAddress string
	legacyDirs              []string
}

var errDaemonLockLost = errors.New("daemon lifetime lock lost")

type daemonResources struct {
	ownerDir string
	locks    []*local.Lock // Owner lock, known legacy locks, then the active data lock.
	listener net.Listener
}

func (r daemonResources) close() {
	if r.listener != nil {
		_ = r.listener.Close()
	}
	closeLocks(r.locks)
}

func reserveDaemon(ctx context.Context, paths local.Paths, address string, scope daemonScope) (daemonResources, error) {
	resources := daemonResources{ownerDir: local.DefaultOwnerDirectory()}
	if scope.lockBase != "" {
		resources.ownerDir = local.OwnerDirectory(scope.lockBase)
	}
	ownerLock, err := local.AcquireOwner(resources.ownerDir)
	if err != nil {
		return daemonResources{}, errors.New("owner lock held or unsafe; connect to the running daemon or update it manually")
	}
	resources.locks = append(resources.locks, ownerLock)
	ready := false
	defer func() {
		if !ready {
			resources.close()
		}
	}()
	legacyDirs := scope.legacyDirs
	if legacyDirs == nil {
		legacyDirs, err = knownLegacyDirectories(paths.TokenFile)
		if err != nil {
			return daemonResources{}, err
		}
	}
	legacyLocks, err := legacyDataLocks(legacyDirs, paths.DataDir)
	if err != nil {
		return daemonResources{}, err
	}
	resources.locks = append(resources.locks, legacyLocks...)
	resources.listener, err = reserveAPIListener(ctx, address, scope.legacyAddress)
	if err != nil {
		return daemonResources{}, err
	}
	dataLock, err := local.Acquire(paths.DataDir)
	if err != nil {
		return daemonResources{}, errors.New("data directory locked or unsafe; connect to the running daemon or update it manually")
	}
	resources.locks = append(resources.locks, dataLock)
	ready = true
	return resources, nil
}

func knownLegacyDirectories(tokenFile string) ([]string, error) {
	defaults, err := local.Resolve("", tokenFile)
	if err != nil {
		return nil, err
	}
	dirs := []string{defaults.DataDir}
	if home, homeErr := os.UserHomeDir(); homeErr == nil {
		conventional := local.DefaultDataDir(home)
		if conventional != defaults.DataDir {
			dirs = append(dirs, conventional)
		}
	}
	return dirs, nil
}

func legacyDataLocks(dirs []string, selected string) ([]*local.Lock, error) {
	var locks []*local.Lock
	for _, dir := range dirs {
		if dir == selected {
			continue
		}
		lock, lockErr := local.AcquireExistingDataLock(dir)
		if lockErr != nil {
			closeLocks(locks)
			return nil, errors.New("known legacy data directory is locked or unsafe; connect to the running daemon or update it manually")
		}
		if lock != nil {
			locks = append(locks, lock)
		}
	}
	return locks, nil
}

func closeLocks(locks []*local.Lock) {
	for i := len(locks) - 1; i >= 0; i-- {
		_ = locks[i].Close()
	}
}

func reserveAPIListener(ctx context.Context, address, legacy string) (net.Listener, error) {
	config := &net.ListenConfig{}
	if legacy != "" && legacy != address {
		probe, err := config.Listen(ctx, "tcp4", legacy)
		if err != nil {
			return nil, errors.New("known legacy API address is occupied; connect to the running daemon or update it manually")
		}
		_ = probe.Close()
	}
	listener, err := config.Listen(ctx, "tcp4", address)
	if err != nil {
		return nil, errors.New("cannot bind local API; connect to the running daemon or update it manually")
	}
	return listener, nil
}

// watchDaemonLocks also checks synchronously at HTTP and ACP admission. A
// lost lock cancels serving and workers, even when the daemon has no traffic.
func watchDaemonLocks(ctx context.Context, cancel context.CancelCauseFunc, locks []*local.Lock) (check func() error, stop func()) {
	check = func() error {
		for _, lock := range locks {
			if !lock.Valid() {
				cancel(errDaemonLockLost)
				return errDaemonLockLost
			}
		}
		return ctx.Err()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if check() != nil {
					return
				}
			}
		}
	}()
	return check, func() {
		cancel(nil)
		<-done
	}
}
