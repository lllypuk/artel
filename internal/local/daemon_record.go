package local

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"uuid"
)

const daemonProtocolVersion = 1

const daemonRecordName = "instance.json"

// Fixed in installed binaries. Isolated process fixtures link all binaries
// against the same temporary owner scope.
const defaultOwnerLockBase = "/tmp"

var ownerLockBase = defaultOwnerLockBase

func DefaultOwnerDirectory() string { return OwnerDirectory(effectiveOwnerLockBase()) }

// OwnerDirectory identifies the local owner independently of server settings.
// base is fixed by the daemon build and can be set for isolated test binaries.
func OwnerDirectory(base string) string {
	return filepath.Join(base, "artel-owner-"+strconv.Itoa(os.Getuid()))
}

// DaemonRecord is the owner's last published discovery record. It contains only
// public identity data. A record is not proof that the daemon is still running.
type DaemonRecord struct {
	Version            int    `json:"version"`
	Endpoint           string `json:"endpoint"`
	DatabaseInstanceID string `json:"database_instance_id"`
	CertificateSHA256  string `json:"certificate_sha256"`
}

func (r DaemonRecord) validate() error {
	if r.Version != daemonProtocolVersion {
		return errors.New("incompatible daemon discovery version; upgrade arteld and its clients together")
	}
	id, err := uuid.Parse(r.DatabaseInstanceID)
	if err != nil || id == uuid.Nil() || id.String() != r.DatabaseInstanceID || !isLowerHex64(r.CertificateSHA256) {
		return errors.New("invalid daemon identity")
	}
	if !strings.HasPrefix(r.Endpoint, "https://") {
		return errors.New("incompatible daemon discovery transport; upgrade arteld and its clients together")
	}
	return Endpoint(r.Endpoint)
}

// ReadDaemonRecord reads the private discovery file and validates its format.
func ReadDaemonRecord(ownerDir string) (DaemonRecord, error) {
	data, err := ReadSingleLinkPrivateFile(filepath.Join(ownerDir, daemonRecordName))
	if err != nil {
		return DaemonRecord{}, err
	}
	var record DaemonRecord
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&record) != nil || decoder.Decode(new(any)) != io.EOF {
		return DaemonRecord{}, errors.New("invalid daemon discovery record")
	}
	return record, record.validate()
}

// PublishDaemonRecord replaces stale discovery, including malformed JSON, while
// holding the owner lock. An unsafe existing path still makes startup fail.
func PublishDaemonRecord(ownerDir string, lock *Lock, record DaemonRecord) error {
	if lock == nil || lock.path != filepath.Join(ownerDir, "owner.lock") || !lock.Valid() {
		return errors.New("daemon owner lock lost")
	}
	if err := record.validate(); err != nil {
		return err
	}
	path := filepath.Join(ownerDir, daemonRecordName)
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if privateInfo(info, false) != nil {
			return errors.New("unsafe daemon discovery file")
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Nlink != 1 {
			return errors.New("unsafe daemon discovery file")
		}
	case !errors.Is(err, os.ErrNotExist):
		return errors.New("cannot inspect daemon discovery file")
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return WritePrivateFile(path, append(data, '\n'), info != nil)
}

// AcquireOwner fences concurrent starts within the local owner's scope.
func AcquireOwner(ownerDir string) (*Lock, error) {
	return acquire(ownerDir, "owner.lock")
}
