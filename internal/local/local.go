// Package local owns private paths, credentials and the daemon's lifetime lock.
package local

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Paths holds independent local storage and credential locations.
type Paths struct{ DataDir, TokenFile string }

// DefaultDataDir is the pre-XDG fallback used by older daemons.
func DefaultDataDir(home string) string { return filepath.Join(home, ".local", "share", "artel", "v2") }

// Resolve applies XDG defaults without consulting the working directory.
func Resolve(dataDir, tokenFile string) (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil && (dataDir == "" && os.Getenv("XDG_DATA_HOME") == "" || tokenFile == "" && os.Getenv("XDG_CONFIG_HOME") == "") {
		return Paths{}, errors.New("home directory unavailable")
	}
	if dataDir == "" {
		base := os.Getenv("XDG_DATA_HOME")
		if base == "" {
			dataDir = DefaultDataDir(home)
		} else {
			dataDir = filepath.Join(base, "artel", "v2")
		}
	}
	if tokenFile == "" {
		base := os.Getenv("XDG_CONFIG_HOME")
		if base == "" {
			base = filepath.Join(home, ".config")
		}
		tokenFile = filepath.Join(base, "artel", "local-owner.token")
	}
	if !filepath.IsAbs(dataDir) || !filepath.IsAbs(tokenFile) {
		return Paths{}, errors.New("local paths must be absolute")
	}
	return Paths{filepath.Clean(dataDir), filepath.Clean(tokenFile)}, nil
}

func noSymlinks(path string) error {
	for p := filepath.Clean(path); ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.New("cannot inspect local path")
		}
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return errors.New("symlink local path rejected")
		}
		if p == filepath.Dir(p) {
			return nil
		}
	}
}

func privateInfo(info os.FileInfo, dir bool) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	expected := os.FileMode(0o600)
	if dir {
		expected = 0o700
	}
	if !ok || int64(stat.Uid) != int64(os.Getuid()) || info.Mode().Perm() != expected || info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 || info.IsDir() != dir || !dir && !info.Mode().IsRegular() {
		return errors.New("unsafe local ownership or permissions")
	}
	return nil
}

func privateDir(path string) error {
	if err := noSymlinks(path); err != nil {
		return err
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return errors.New("cannot create private directory")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return errors.New("cannot inspect private directory")
	}
	return privateInfo(info, true)
}

// BlockReactionTokenPrefix domain-separates per-binding block-reaction credentials
// from bare 64-hex owner, ACP request grant, observer, and delivery tokens.
// #nosec G101 -- Public non-secret format prefix, not a credential value.
const BlockReactionTokenPrefix = "artel_br1_"

const blockReactionTokenLen = len(BlockReactionTokenPrefix) + 64

// ValidBlockReactionToken reports whether token matches the strict prefixed
// block-reaction credential format: artel_br1_<64 lowercase hex>.
func ValidBlockReactionToken(token string) bool {
	if len(token) != blockReactionTokenLen || !strings.HasPrefix(token, BlockReactionTokenPrefix) {
		return false
	}
	return isLowerHex64(token[len(BlockReactionTokenPrefix):])
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validBareHexToken(token string) bool {
	decoded, err := hex.DecodeString(token)
	return err == nil && len(decoded) == 32
}

func readPrivateToken(path string, tokenLen int, valid func(string) bool) (string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", errors.New("credential path must be absolute")
	}
	if err := noSymlinks(path); err != nil {
		return "", err
	}
	parent, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return "", errors.New("credential directory unavailable")
	}
	if err = privateInfo(parent, true); err != nil {
		return "", err
	}
	// O_NOFOLLOW prevents replacement of the final component with a symlink.
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", errors.New("credential unavailable")
	}
	// #nosec G115 -- Successful syscall.Open returns a nonnegative descriptor.
	f := os.NewFile(uintptr(fd), "credential")
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", errors.New("credential unavailable")
	}
	if err = privateInfo(info, false); err != nil {
		return "", err
	}
	if info.Size() != int64(tokenLen+1) {
		return "", errors.New("invalid credential format")
	}
	buf := make([]byte, tokenLen+1)
	n, err := io.ReadFull(f, buf)
	if err != nil || n != len(buf) {
		return "", errors.New("credential read failed")
	}
	token := string(buf[:tokenLen])
	if buf[tokenLen] != '\n' || !valid(token) {
		return "", errors.New("invalid credential format")
	}
	return token, nil
}

// ReadToken refuses symlinks and unsafe files before reading any bare 64-hex credential.
func ReadToken(path string) (string, error) {
	return readPrivateToken(path, 64, validBareHexToken)
}

// ReadBlockReactionToken refuses symlinks, unsafe files, and bare 64-hex credentials;
// it accepts only strict prefixed block-reaction tokens (artel_br1_<64 lowercase hex>).
func ReadBlockReactionToken(path string) (string, error) {
	return readPrivateToken(path, blockReactionTokenLen, ValidBlockReactionToken)
}

// ErrTokenExists indicates an exclusive credential publication lost to an
// already-existing path. Callers must not read or remove the existing file on
// an unconfirmed fresh creation.
var ErrTokenExists = errors.New("credential already exists")

func createTokenExclusive(path, prefix string) (string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", errors.New("credential path must be absolute")
	}
	if err := privateDir(filepath.Dir(path)); err != nil {
		return "", err
	}
	if err := noSymlinks(path); err != nil {
		return "", err
	}
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", errors.New("credential generation failed")
	}
	token := prefix + hex.EncodeToString(bytes)
	f, err := os.CreateTemp(filepath.Dir(path), ".token-*")
	if err != nil {
		return "", errors.New("credential creation failed")
	}
	// #nosec G703 -- Name is generated by CreateTemp in the validated private directory.
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err = f.WriteString(token + "\n"); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return "", errors.New("credential write failed")
	}
	if err = os.Link(f.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", ErrTokenExists
		}
		return "", errors.New("credential publication failed")
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return "", errors.New("credential directory unavailable")
	}
	syncErr := dir.Sync()
	_ = dir.Close()
	if syncErr != nil {
		return "", errors.New("credential directory sync failed")
	}
	return token, nil
}

// CreateTokenExclusive atomically generates and publishes a new private 0600
// bare 64-hex credential file without replacing or returning an existing file.
// Under concurrent calls targeting the same path, at most one caller succeeds
// and all losers receive ErrTokenExists.
func CreateTokenExclusive(path string) (string, error) {
	return createTokenExclusive(path, "")
}

// CreateBlockReactionTokenExclusive atomically generates and publishes a new
// private 0600 prefixed block-reaction credential file (artel_br1_<64 lowercase hex>)
// without replacing or returning an existing file. Under concurrent calls targeting
// the same path, at most one caller succeeds and all losers receive ErrTokenExists.
func CreateBlockReactionTokenExclusive(path string) (string, error) {
	return createTokenExclusive(path, BlockReactionTokenPrefix)
}

// InitToken atomically publishes a complete credential and never replaces one.
func InitToken(path string) (string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", errors.New("credential path must be absolute")
	}
	if err := privateDir(filepath.Dir(path)); err != nil {
		return "", err
	}
	if _, err := os.Lstat(path); err == nil {
		return ReadToken(path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("credential unavailable")
	}
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", errors.New("credential generation failed")
	}
	token := hex.EncodeToString(bytes)
	f, err := os.CreateTemp(filepath.Dir(path), ".owner-*")
	if err != nil {
		return "", errors.New("credential creation failed")
	}
	// #nosec G703 -- Name is generated by CreateTemp in the validated private directory.
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err = f.WriteString(token + "\n"); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return "", errors.New("credential write failed")
	}
	if err = os.Link(f.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return "", errors.New("credential publication failed")
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return "", errors.New("credential directory unavailable")
	}
	syncErr := dir.Sync()
	_ = dir.Close()
	if syncErr != nil {
		return "", errors.New("credential directory sync failed")
	}
	return ReadToken(path)
}

// Lock holds an advisory file lock until Close. The lock file is never unlinked.
type Lock struct {
	file *os.File
	path string
}

// Acquire refuses a second daemon using the same data directory.
func Acquire(dir string) (*Lock, error) { return acquire(dir, "daemon.lock") }

// AcquireExistingDataLock fences a known legacy data directory without
// creating a directory or lock for an installation that does not exist.
func AcquireExistingDataLock(dir string) (*Lock, error) {
	if err := ValidatePrivateDir(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return openLock(filepath.Join(dir, "daemon.lock"), 0)
}

// AcquireFileLock serializes writers to a private file across atomic renames.
// Hashing the base name keeps the sibling lock name within filesystem limits.
func AcquireFileLock(path string) (*Lock, error) {
	if err := ValidatePrivateFileDestination(path); err != nil {
		return nil, err
	}
	name := sha256.Sum256([]byte(filepath.Base(path)))
	return acquire(filepath.Dir(path), ".artel-"+hex.EncodeToString(name[:])+".lock")
}

func acquire(dir, name string) (*Lock, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("data directory must be absolute")
	}
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	return openLock(filepath.Join(dir, name), syscall.O_CREAT)
}

func openLock(path string, flags int) (*Lock, error) {
	fd, err := syscall.Open(path, flags|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0o600)
	if errors.Is(err, os.ErrNotExist) && flags == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("cannot open daemon lock")
	}
	// #nosec G115 -- Successful syscall.Open returns a nonnegative descriptor.
	f := os.NewFile(uintptr(fd), "daemon lock")
	info, err := f.Stat()
	if err == nil {
		err = privateInfo(info, false)
	}
	if err == nil {
		err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err != nil {
		_ = f.Close()
		return nil, errors.New("data directory locked or unsafe")
	}
	return &Lock{file: f, path: path}, nil
}

// Close releases the lifetime lock.
func (l *Lock) Close() error { return l.file.Close() }

// Valid checks that the held descriptor still fences the published lock path.
func (l *Lock) Valid() bool {
	if ValidatePrivateDir(filepath.Dir(l.path)) != nil {
		return false
	}
	held, err := l.file.Stat()
	if err != nil {
		return false
	}
	current, err := os.Lstat(l.path)
	return err == nil && privateInfo(current, false) == nil && os.SameFile(held, current)
}

// ListenAddress validates a numeric IPv4 loopback bind, including ephemeral port 0.
func ListenAddress(address string) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil || host != "127.0.0.1" {
		return errors.New("listen address must be 127.0.0.1:<port>")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 0 || n > 65535 || strconv.Itoa(n) != port {
		return errors.New("invalid local port")
	}
	return nil
}

// Endpoint validates an optional daemon address selector. Both schemes select
// the same numeric loopback address. Daemon clients always use TLS.
func Endpoint(endpoint string) error {
	if endpoint == "" {
		return nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || endpoint != u.Scheme+"://"+u.Host {
		return errors.New("endpoint must be a numeric loopback URL with a port")
	}
	if err = ListenAddress(u.Host); err != nil {
		return err
	}
	if u.Port() == "0" {
		return errors.New("endpoint port must be nonzero")
	}
	return nil
}
