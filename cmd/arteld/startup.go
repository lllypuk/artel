package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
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

func tokenCollidesWithOwnerControl(tokenFile, ownerDir string) bool {
	if tokenFile == "" || ownerDir == "" {
		return false
	}
	cleanToken := filepath.Clean(tokenFile)
	cleanOwner := filepath.Clean(ownerDir)
	if matchesOwnerControlPath(cleanToken, cleanOwner) {
		return true
	}
	resolvedOwner := cleanOwner
	if r, err := filepath.EvalSymlinks(cleanOwner); err == nil {
		resolvedOwner = r
	} else if parent, err := filepath.EvalSymlinks(filepath.Dir(cleanOwner)); err == nil {
		resolvedOwner = filepath.Join(parent, filepath.Base(cleanOwner))
	}
	resolvedToken := cleanToken
	if r, err := filepath.EvalSymlinks(cleanToken); err == nil {
		resolvedToken = r
	} else if parent, err := filepath.EvalSymlinks(filepath.Dir(cleanToken)); err == nil {
		resolvedToken = filepath.Join(parent, filepath.Base(cleanToken))
	}
	return matchesOwnerControlPath(resolvedToken, resolvedOwner)
}

func matchesOwnerControlPath(tokenPath, ownerDir string) bool {
	return tokenPath == ownerDir ||
		tokenPath == filepath.Join(ownerDir, "owner.lock") ||
		tokenPath == filepath.Join(ownerDir, "instance.json")
}

func reserveDaemon(ctx context.Context, paths local.Paths, address string, scope daemonScope) (daemonResources, error) {
	resources := daemonResources{ownerDir: local.DefaultOwnerDirectory()}
	if scope.lockBase != "" {
		resources.ownerDir = local.OwnerDirectory(scope.lockBase)
	}
	if tokenCollidesWithOwnerControl(paths.TokenFile, resources.ownerDir) {
		return daemonResources{}, errors.New("token file conflicts with daemon discovery or lock path")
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
		legacyDirs = knownLegacyDirectories()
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

func knownLegacyDirectories() []string {
	var dirs []string
	add := func(dir string) {
		if !filepath.IsAbs(dir) {
			return
		}
		dir = filepath.Clean(dir)
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	if base := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(base) {
		add(filepath.Join(base, "artel", "v2"))
	}
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		add(local.DefaultDataDir(home))
	}
	return dirs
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

func checkDaemonLocks(ctx context.Context, cancel context.CancelCauseFunc, locks []*local.Lock) func() error {
	return func() error {
		for _, lock := range locks {
			if !lock.Valid() {
				cancel(errDaemonLockLost)
				return errDaemonLockLost
			}
		}
		return ctx.Err()
	}
}

// watchDaemonLocks also checks synchronously at HTTP and ACP admission. A
// lost lock cancels serving and workers, even when the daemon has no traffic.
func watchDaemonLocks(ctx context.Context, cancel context.CancelCauseFunc, locks []*local.Lock) (check func() error, stop func()) {
	check = checkDaemonLocks(ctx, cancel, locks)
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
