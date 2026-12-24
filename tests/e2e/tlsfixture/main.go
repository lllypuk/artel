//go:build artel_e2e

// tlsfixture provisions a private TLS identity for an isolated process fixture.
package main

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"uuid"

	"github.com/lllypuk/artel/internal/local"
)

func provision(address, databaseID string) error {
	if local.ValidatePrivateDir(local.DefaultOwnerDirectory()) != nil {
		return errors.New("fixture owner scope unavailable")
	}
	if databaseID == "" {
		databaseID = uuid.NewV4().String()
	}
	record, config, err := local.NewDaemonTLS(address, databaseID)
	if err != nil {
		return err
	}
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	dir := filepath.Join(local.DefaultOwnerDirectory(), "fixtures", port)
	lock, err := local.AcquireOwner(dir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	cert := config.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		return err
	}
	if err = local.WritePrivateFile(filepath.Join(dir, "server.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), true); err != nil {
		return err
	}
	if err = local.WritePrivateFile(filepath.Join(dir, "key.pem"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), true); err != nil {
		return err
	}
	return local.PublishDaemonRecord(dir, lock, record)
}

func main() {
	if len(os.Args) != 3 {
		os.Exit(2)
	}
	if err := provision(os.Args[1], os.Args[2]); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
