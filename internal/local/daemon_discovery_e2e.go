//go:build artel_e2e

package local

import (
	"path/filepath"
	"strings"
)

// The process fixtures may run additional TLS listeners for fault injection.
// Each publishes an independent record in the isolated build's owner scope.
func discoveryDirectory(endpoint string) string {
	scope := DefaultOwnerDirectory()
	if ownerLockBase != defaultOwnerLockBase && Endpoint(endpoint) == nil {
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
