//go:build !artel_e2e

package local

func effectiveOwnerLockBase() string { return ownerLockBase }

func discoveryDirectory(string) string { return DefaultOwnerDirectory() }
