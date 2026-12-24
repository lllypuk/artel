// Package localtest supplies pinned HTTPS fixtures for Artel tests.
package localtest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/local"
)

var fixtures sync.Map
var records sync.Map

func Register(t testing.TB, connection local.DaemonConnection) {
	t.Helper()
	fixtures.Store(connection.Endpoint(), connection)
	t.Cleanup(func() { fixtures.Delete(connection.Endpoint()) })
}

func RegisterDirectory(t testing.TB, endpoint, ownerDir string) {
	t.Helper()
	connection, err := local.DiscoverDaemonIn(endpoint, ownerDir)
	if err != nil {
		t.Fatal(err)
	}
	Register(t, connection)
}

func Discover(endpoint string) (local.DaemonConnection, error) {
	endpoint = "https://" + strings.TrimPrefix(strings.TrimPrefix(endpoint, "https://"), "http://")
	connection, ok := fixtures.Load(endpoint)
	if !ok {
		return local.DaemonConnection{}, fmt.Errorf("%w: no fixture daemon discovery for address", local.ErrDaemonDiscoveryNotFound)
	}
	return connection.(local.DaemonConnection), nil
}

func Daemon(t testing.TB, endpoint string) local.DaemonConnection {
	t.Helper()
	connection, err := Discover(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	return connection
}

func NewServer(t testing.TB, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	Start(t, srv)
	return srv
}

func Start(t testing.TB, srv *httptest.Server) {
	t.Helper()
	record, config, err := local.NewDaemonTLS(srv.Listener.Addr().String(), uuid.NewV4().String())
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	connection, err := local.PinnedDaemon(record.Endpoint, record)
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	srv.TLS = config
	srv.StartTLS()
	Register(t, connection)
	records.Store(srv.URL, record)
	t.Cleanup(func() { records.Delete(srv.URL) })
}

func Record(t testing.TB, srv *httptest.Server) local.DaemonRecord {
	t.Helper()
	record, ok := records.Load(srv.URL)
	if !ok {
		t.Fatal("no fixture daemon record")
	}
	return record.(local.DaemonRecord)
}

// Publish exposes the fixture identity to an isolated client process.
func Publish(t testing.TB, srv *httptest.Server, ownerDir string) {
	t.Helper()
	record := Record(t, srv)
	lock, err := local.AcquireOwner(ownerDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err = local.PublishDaemonRecord(ownerDir, lock, record); err != nil {
		t.Fatal(err)
	}
}
