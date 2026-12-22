//go:build !artel_e2e

package local

func discoveryDirectory(string) string { return DefaultOwnerDirectory() }
