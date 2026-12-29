//go:build artel_e2e

package local

import (
	"os"
	"path/filepath"
	"strings"
)

func effectiveOwnerLockBase() string {
	if ownerLockBase != defaultOwnerLockBase {
		return ownerLockBase
	}
	exe, err := os.Executable()
	if err != nil {
		panic("artel_e2e: cannot resolve executable path: " + err.Error())
	}
	dir := filepath.Clean(filepath.Dir(exe))
	if dir == "" || dir == "/" || dir == defaultOwnerLockBase {
		panic("artel_e2e: refusing unsafe owner lock base: " + dir)
	}
	return dir
}

// The process fixtures may run additional TLS listeners for fault injection.
// Each publishes an independent record in the isolated build's owner scope.
func discoveryDirectory(endpoint string) string {
	base := effectiveOwnerLockBase()
	scope := OwnerDirectory(base)
	if base != defaultOwnerLockBase && Endpoint(endpoint) == nil {
		address := strings.TrimPrefix(strings.TrimPrefix(endpoint, "https://"), "http://")
		record, err := ReadDaemonRecord(scope)
		if err == nil && record.Endpoint == "https://"+address {
			return scope
		}
		_, port, _ := strings.Cut(address, ":")
		if port != "" {
			fixture := filepath.Join(scope, "fixtures", port)
			if ValidatePrivateDir(fixture) == nil {
				return fixture
			}
		}
	}
	return scope
}
