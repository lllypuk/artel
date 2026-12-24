package main

import "github.com/lllypuk/artel/internal/localtest"

func init() {
	discoverDaemon = localtest.Discover
}
