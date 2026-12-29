//go:build artel_e2e

package main

func init() {
	if legacyAddress == "127.0.0.1:7331" {
		legacyAddress = "127.0.0.1:0"
	}
}
