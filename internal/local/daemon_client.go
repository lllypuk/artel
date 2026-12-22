package local

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ErrDaemonDatabaseChanged indicates discovery now points to a different database.
var ErrDaemonDatabaseChanged = errors.New("verified daemon database changed; reconnect explicitly")

// ErrDaemonDiscoveryNotFound indicates no local daemon discovery record exists yet.
var ErrDaemonDiscoveryNotFound = errors.New("trusted daemon discovery unavailable; check the daemon address or upgrade arteld and its clients together")

var errDaemonDiscoveryUnavailable = errors.New("trusted daemon discovery unavailable; check the daemon address or upgrade arteld and its clients together")

// DaemonConnection binds a client to one address and database. Owner discovery
// may authorize a new server certificate for that same database after restart.
type DaemonConnection struct {
	record   DaemonRecord
	ownerDir string
}

func (c DaemonConnection) Endpoint() string { return c.record.Endpoint }

// DiscoverDaemon uses the installed client's fixed owner scope as its trust source.
func DiscoverDaemon(endpoint string) (DaemonConnection, error) {
	return DiscoverDaemonIn(endpoint, discoveryDirectory(endpoint))
}

func DiscoverDaemonIn(endpoint, ownerDir string) (DaemonConnection, error) {
	record, err := ReadDaemonRecord(ownerDir)
	if err != nil {
		if isDaemonDiscoveryAbsent(ownerDir) {
			return DaemonConnection{}, ErrDaemonDiscoveryNotFound
		}
		return DaemonConnection{}, fmt.Errorf("%w: %w", errDaemonDiscoveryUnavailable, err)
	}
	connection, err := PinnedDaemon(endpoint, record)
	if err != nil {
		return DaemonConnection{}, err
	}
	connection.ownerDir = ownerDir
	return connection, nil
}

func isDaemonDiscoveryAbsent(ownerDir string) bool {
	if err := ValidatePrivateDir(ownerDir); err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	_, err := os.Lstat(filepath.Join(ownerDir, daemonRecordName))
	return errors.Is(err, os.ErrNotExist)
}

// PinnedDaemon uses the identity supplied through an already trusted grant.
func PinnedDaemon(endpoint string, record DaemonRecord) (DaemonConnection, error) {
	if err := record.validate(); err != nil {
		return DaemonConnection{}, err
	}
	if err := Endpoint(endpoint); err != nil {
		return DaemonConnection{}, err
	}
	if endpoint != "" && "https://"+strings.TrimPrefix(strings.TrimPrefix(endpoint, "https://"), "http://") != record.Endpoint {
		return DaemonConnection{}, errors.New("endpoint does not match verified daemon discovery; check the configured address")
	}
	return DaemonConnection{record: record}, nil
}

// SameDatabase reports whether two trusted connections select the same durable
// database, including when a manually restarted daemon moves to another port.
func (c DaemonConnection) SameDatabase(other DaemonConnection) bool {
	return c.record.DatabaseInstanceID == other.record.DatabaseInstanceID
}

func (c DaemonConnection) HTTPClient(timeout time.Duration) *http.Client {
	var headerTimeout time.Duration
	if timeout == 0 {
		headerTimeout = 10 * time.Second
	}
	return &http.Client{
		Transport:     &discoveryTransport{connection: c, headerTimeout: headerTimeout},
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type discoveryTransport struct {
	connection    DaemonConnection
	headerTimeout time.Duration
	mu            sync.Mutex
	record        DaemonRecord
	client        *http.Client
}

func (t *discoveryTransport) active() (*http.Client, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	record := t.connection.record
	if t.connection.ownerDir != "" {
		current, err := DiscoverDaemonIn("", t.connection.ownerDir)
		if err != nil {
			return nil, err
		}
		if !t.connection.SameDatabase(current) {
			return nil, ErrDaemonDatabaseChanged
		}
		if current.Endpoint() != record.Endpoint {
			return nil, errors.New("endpoint does not match verified daemon discovery; check the configured address")
		}
		record = current.record
	}
	if t.client == nil || record != t.record {
		client, err := newDaemonClient(record, t.connection.Endpoint(), t.headerTimeout)
		if err != nil {
			return nil, err
		}
		if t.client != nil {
			t.client.CloseIdleConnections()
		}
		t.client, t.record = client, record
	}
	return t.client, nil
}

func (t *discoveryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	client, err := t.active()
	if err != nil {
		return nil, err
	}
	return client.Transport.RoundTrip(req)
}

func (t *discoveryTransport) CloseIdleConnections() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.client != nil {
		t.client.CloseIdleConnections()
	}
}
