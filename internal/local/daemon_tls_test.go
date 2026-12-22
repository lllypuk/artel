package local

import (
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"
)

func TestVerifiedDaemonReconnect(t *testing.T) {
	address := "127.0.0.1:0"
	first := listenDaemonFixture(t, address)
	address = first.Addr().String()
	database := uuid.NewV4().String()
	record, config, err := NewDaemonTLS(address, database)
	if err != nil {
		t.Fatal(err)
	}
	var goodRequests atomic.Int64
	original := serveDaemonFixture(t, first, config, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer fixture-credential" {
			goodRequests.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	client, err := newDaemonClient(record, record.Endpoint, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, record.Endpoint+"/fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer fixture-credential")
	req.Header.Set("X-Artel-Participant", uuid.NewV4().String())
	req.Header.Set("X-Artel-Claim", uuid.NewV4().String())
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusNoContent || goodRequests.Load() != 1 {
		t.Fatal("verified endpoint did not receive the credential")
	}
	if err = original.Close(); err != nil {
		t.Fatal(err)
	}
	client.CloseIdleConnections()
	second := listenDaemonFixture(t, address)
	replacement, replacementTLS, err := NewDaemonTLS(address, database)
	if err != nil {
		t.Fatal(err)
	}
	var unexpected atomic.Int64
	serveDaemonFixture(t, second, replacementTLS, func(w http.ResponseWriter, r *http.Request) {
		unexpected.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	if res, err = client.Do(req); err == nil {
		_ = res.Body.Close()
		t.Fatal("reconnect trusted a different daemon key")
	}
	binding, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		record.Endpoint+"/acp/v1/block-reaction-bindings/"+uuid.NewV4().String()+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	binding.Header.Set("Authorization", "Bearer "+BlockReactionTokenPrefix+strings.Repeat("a", 64))
	if res, err = client.Do(binding); err == nil {
		_ = res.Body.Close()
		t.Fatal("reconnect sent a scoped binding credential to an unverified peer")
	}
	replacement.DatabaseInstanceID = uuid.NewV4().String()
	mismatched, err := newDaemonClient(replacement, replacement.Endpoint, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res, err = mismatched.Do(req); err == nil {
		_ = res.Body.Close()
		t.Fatal("pinned key accepted a different database identity")
	}
	replacement.Version++
	if _, err = newDaemonClient(replacement, replacement.Endpoint, 0); err == nil {
		t.Fatal("unsupported discovery version was accepted")
	}
	if _, err = newDaemonClient(record, "https://127.0.0.1:1", 0); err == nil {
		t.Fatal("explicit endpoint changed the discovery scope")
	}
	record.Endpoint = "http://" + address
	if _, err = newDaemonClient(record, record.Endpoint, 0); err == nil {
		t.Fatal("verified transport allowed plaintext")
	}
	if unexpected.Load() != 0 {
		t.Fatal("unverified listener received HTTP request data")
	}
}

func listenDaemonFixture(t *testing.T, address string) net.Listener {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func serveDaemonFixture(t *testing.T, listener net.Listener, config *tls.Config, handler http.HandlerFunc) *http.Server {
	t.Helper()
	server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	done := make(chan error, 1)
	go func() { done <- server.Serve(tls.NewListener(listener, config)) }()
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("test TLS server shutdown: %v", err)
		}
	})
	return server
}

func TestDiscoverDaemonDistinguishesAbsentFromCorruptOrIncompatible(t *testing.T) {
	missingDir := filepath.Join(t.TempDir(), "absent-owner")
	if _, err := DiscoverDaemonIn("", missingDir); !errors.Is(err, ErrDaemonDiscoveryNotFound) {
		t.Fatalf("missing owner dir: got %v, want ErrDaemonDiscoveryNotFound", err)
	}

	emptyOwner := filepath.Join(t.TempDir(), "empty-owner")
	if err := os.Mkdir(emptyOwner, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := DiscoverDaemonIn("", emptyOwner); !errors.Is(err, ErrDaemonDiscoveryNotFound) {
		t.Fatalf("missing instance.json: got %v, want ErrDaemonDiscoveryNotFound", err)
	}

	// Corrupted JSON must NOT be treated as absent.
	corruptPath := filepath.Join(emptyOwner, daemonRecordName)
	if err := os.WriteFile(corruptPath, []byte("{bad json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DiscoverDaemonIn("", emptyOwner); err == nil || errors.Is(err, ErrDaemonDiscoveryNotFound) {
		t.Fatalf("corrupted instance.json must return verification error, got %v", err)
	}

	// Incompatible protocol version must NOT be treated as absent.
	badVer := `{"version":999,"endpoint":"https://127.0.0.1:7331","database_instance_id":"11111111-1111-4111-8111-111111111111","certificate_sha256":"` + strings.Repeat("a", 64) + `"}` + "\n"
	if err := os.WriteFile(corruptPath, []byte(badVer), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DiscoverDaemonIn("", emptyOwner); err == nil || errors.Is(err, ErrDaemonDiscoveryNotFound) {
		t.Fatalf("incompatible version must return verification error, got %v", err)
	}

	// Unsafe permissions must NOT be treated as absent.
	// #nosec G302 -- Intentional unsafe mode for test.
	if err := os.Chmod(corruptPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := DiscoverDaemonIn("", emptyOwner); err == nil || errors.Is(err, ErrDaemonDiscoveryNotFound) {
		t.Fatalf("unsafe permissions must return verification error, got %v", err)
	}
}
