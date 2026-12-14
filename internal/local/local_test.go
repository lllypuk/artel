package local

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func TestPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	p, err := Resolve("", "")
	if err != nil || p.DataDir != filepath.Join(home, ".local/share/artel/v2") || p.TokenFile != filepath.Join(home, ".config/artel/local-owner.token") {
		t.Fatalf("defaults: %+v %v", p, err)
	}
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	p, err = Resolve("", "")
	if err != nil || p.DataDir != filepath.Join(home, "data/artel/v2") {
		t.Fatal("XDG defaults")
	}
	p, err = Resolve(filepath.Join(home, "explicit"), filepath.Join(home, "credential"))
	if err != nil || p.TokenFile != filepath.Join(home, "credential") {
		t.Fatal("overrides")
	}
	if _, err = Resolve("relative", ""); err == nil {
		t.Fatal("relative path accepted")
	}
}

func TestExplicitPathsWithoutHome(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	if _, err := Resolve(filepath.Join(base, "data"), filepath.Join(base, "token")); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve("", ""); err == nil {
		t.Fatal("missing home accepted")
	}
}

func TestSpecialCredentialFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "token")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadToken(path); err == nil {
		t.Fatal("FIFO credential accepted")
	}
}

func TestTokenLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "owner.token")
	first, err := InitToken(path)
	if err != nil || len(first) != 64 {
		t.Fatalf("init: %v", err)
	}
	second, err := InitToken(path)
	if err != nil || second != first {
		t.Fatal("credential replaced")
	}
	read, err := ReadToken(path)
	if err != nil || read != first {
		t.Fatal("read")
	}
	chmodFixture(t, path, 0o644)
	if _, err = InitToken(path); err == nil || strings.Contains(err.Error(), first) {
		t.Fatal("unsafe file accepted or secret leaked")
	}
	chmodFixture(t, path, 0o600)
	chmodFixture(t, filepath.Dir(path), 0o755)
	if _, err = ReadToken(path); err == nil {
		t.Fatal("unsafe parent accepted")
	}
}

func TestTokenConcurrentInit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "owner.token")
	var wg sync.WaitGroup
	results := make(chan string, 8)
	for range 8 {
		wg.Go(func() {
			token, err := InitToken(path)
			if err != nil {
				t.Error(err)
				return
			}
			results <- token
		})
	}
	wg.Wait()
	close(results)
	first := ""
	for token := range results {
		if first == "" {
			first = token
		}
		if token != first {
			t.Fatal("different credentials")
		}
	}
}

func chmodFixture(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	// #nosec G302 -- Deliberately unsafe permissions on test-owned fixtures exercise rejection.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func initFixture(t *testing.T, path string) {
	t.Helper()
	if _, err := InitToken(path); err != nil {
		t.Fatal(err)
	}
}

func TestUnsafePaths(t *testing.T) {
	for _, kind := range []string{"file-link", "parent-link", "data-link", "lock-link", "bad-token", "unsafe-data"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, "private")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(dir, "token")
			initFixture(t, target)
			link := filepath.Join(base, "link")
			switch kind {
			case "file-link":
				link = filepath.Join(dir, "link")
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
				if _, err := InitToken(link); err == nil {
					t.Fatal("file symlink accepted")
				}
			case "parent-link":
				if err := os.Symlink(dir, link); err != nil {
					t.Fatal(err)
				}
				if _, err := ReadToken(filepath.Join(link, "token")); err == nil {
					t.Fatal("parent symlink accepted")
				}
			case "data-link":
				if err := os.Symlink(dir, link); err != nil {
					t.Fatal(err)
				}
				if _, err := Acquire(link); err == nil {
					t.Fatal("data symlink accepted")
				}
			case "lock-link":
				if err := os.Symlink(target, filepath.Join(dir, "daemon.lock")); err != nil {
					t.Fatal(err)
				}
				if _, err := Acquire(dir); err == nil {
					t.Fatal("lock symlink accepted")
				}
			case "bad-token":
				if err := os.WriteFile(target, []byte("not a token"), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := InitToken(target); err == nil {
					t.Fatal("invalid token accepted")
				}
			case "unsafe-data":
				chmodFixture(t, dir, 0o755)
				if _, err := Acquire(dir); err == nil {
					t.Fatal("unsafe data accepted")
				}
			}
		})
	}
}

func TestLock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	first, err := Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	if second, err2 := Acquire(dir); err2 == nil {
		_ = second.Close()
		t.Fatal("second lock succeeded")
	}
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = again.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestNetworkValidation(t *testing.T) {
	for _, address := range []string{"0.0.0.0:7331", "localhost:7331", "[::1]:7331", "192.168.0.1:7331", "127.0.0.1:-1", "127.0.0.1:65536", "127.0.0.1:abc", "127.0.0.1:01"} {
		if ListenAddress(address) == nil {
			t.Errorf("accepted %s", address)
		}
	}
	for _, address := range []string{"127.0.0.1:7331", "127.0.0.1:0"} {
		if err := ListenAddress(address); err != nil {
			t.Error(err)
		}
	}
	for _, endpoint := range []string{"https://127.0.0.1:7331", "http://localhost:7331", "http://user@127.0.0.1:7331", "http://127.0.0.1:7331/path", "http://127.0.0.1:7331?token=secret", "http://127.0.0.1:0"} {
		if Endpoint(endpoint) == nil {
			t.Errorf("accepted %s", endpoint)
		}
	}
	if err := Endpoint("http://127.0.0.1:7331"); err != nil {
		t.Fatal(err)
	}
}

func TestPrivateDirValidationAndCreation(t *testing.T) {
	base := t.TempDir()
	missing := filepath.Join(base, "missing")
	if err := ValidatePrivateDir(missing); !os.IsNotExist(err) {
		t.Fatalf("expected ErrNotExist for missing dir, got %v", err)
	}
	if err := EnsurePrivateDir(missing); err != nil {
		t.Fatalf("EnsurePrivateDir create failed: %v", err)
	}
	if err := EnsurePrivateDir(missing); err != nil {
		t.Fatalf("EnsurePrivateDir idempotent failed: %v", err)
	}
	if err := ValidatePrivateDir(missing); err != nil {
		t.Fatalf("ValidatePrivateDir failed: %v", err)
	}

	// Nonexistent parent must not be created by EnsurePrivateDir.
	if err := EnsurePrivateDir(filepath.Join(base, "no-such-parent", "child")); err == nil {
		t.Fatal("EnsurePrivateDir created missing parent directory")
	}

	// Unsafe permissions and non-directory files must be rejected.
	unsafeDir := filepath.Join(base, "unsafe")
	if err := os.Mkdir(unsafeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	chmodFixture(t, unsafeDir, 0o755)
	if err := ValidatePrivateDir(unsafeDir); err == nil {
		t.Fatal("ValidatePrivateDir accepted 0755 dir")
	}
	if err := EnsurePrivateDir(unsafeDir); err == nil {
		t.Fatal("EnsurePrivateDir accepted 0755 dir")
	}

	regular := filepath.Join(base, "regular")
	if err := os.WriteFile(regular, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePrivateDir(regular); err == nil {
		t.Fatal("ValidatePrivateDir accepted regular file")
	}
	if err := EnsurePrivateDir(regular); err == nil {
		t.Fatal("EnsurePrivateDir accepted regular file")
	}

	// Symlinks (final component and parent) and relative/unclean paths must be rejected.
	linkDir := filepath.Join(base, "link")
	if err := os.Symlink(missing, linkDir); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"relative", base + "/.", linkDir, filepath.Join(linkDir, "sub")} {
		if err := CheckNoSymlinks(bad); err == nil {
			t.Fatalf("CheckNoSymlinks accepted %q", bad)
		}
		if err := ValidatePrivateDir(bad); err == nil {
			t.Fatalf("ValidatePrivateDir accepted %q", bad)
		}
		if err := EnsurePrivateDir(bad); err == nil {
			t.Fatalf("EnsurePrivateDir accepted %q", bad)
		}
	}
}

func TestCreateTokenExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "priv", "scoped.token")
	const workers = 12
	start := make(chan struct{})
	tokens := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			tokens[idx], errs[idx] = CreateTokenExclusive(path)
		}(i)
	}
	close(start)
	wg.Wait()

	var winnerToken string
	wins, existsCount := 0, 0
	for i := range workers {
		switch {
		case errs[i] == nil:
			wins++
			winnerToken = tokens[i]
		case errors.Is(errs[i], ErrTokenExists):
			existsCount++
			if tokens[i] != "" {
				t.Fatalf("loser %d unexpectedly received token", i)
			}
		default:
			t.Fatalf("worker %d unexpected error: %v", i, errs[i])
		}
	}
	if wins != 1 || existsCount != workers-1 {
		t.Fatalf("expected 1 winner and %d ErrTokenExists, got wins=%d exists=%d", workers-1, wins, existsCount)
	}
	stored, err := ReadToken(path)
	if err != nil || stored != winnerToken {
		t.Fatalf("stored token mismatch: stored=%q winner=%q err=%v", stored, winnerToken, err)
	}
}

func TestBlockReactionTokenValidationAndExclusiveLifecycle(t *testing.T) {
	valid := BlockReactionTokenPrefix + strings.Repeat("a", 64)
	if !ValidBlockReactionToken(valid) {
		t.Fatalf("expected valid prefixed token to pass")
	}
	for _, bad := range []string{
		"",
		strings.Repeat("a", 64),
		BlockReactionTokenPrefix + strings.Repeat("A", 64),
		BlockReactionTokenPrefix + strings.Repeat("a", 63),
		BlockReactionTokenPrefix + strings.Repeat("a", 65),
		"artel_br2_" + strings.Repeat("a", 64),
		BlockReactionTokenPrefix + strings.Repeat("g", 64),
		valid + "\n",
	} {
		if ValidBlockReactionToken(bad) {
			t.Fatalf("unexpectedly accepted invalid block-reaction token %q", bad)
		}
	}

	dir := filepath.Join(t.TempDir(), "priv")
	path := filepath.Join(dir, "binding.token")
	const workers = 12
	start := make(chan struct{})
	tokens := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			tokens[idx], errs[idx] = CreateBlockReactionTokenExclusive(path)
		}(i)
	}
	close(start)
	wg.Wait()

	var winner string
	wins, existsCount := 0, 0
	for i := range workers {
		switch {
		case errs[i] == nil:
			wins++
			winner = tokens[i]
		case errors.Is(errs[i], ErrTokenExists):
			existsCount++
		default:
			t.Fatalf("worker %d unexpected error: %v", i, errs[i])
		}
	}
	if wins != 1 || existsCount != workers-1 || !ValidBlockReactionToken(winner) {
		t.Fatalf("unexpected concurrent create result: wins=%d exists=%d winner=%q", wins, existsCount, winner)
	}
	got, err := ReadBlockReactionToken(path)
	if err != nil || got != winner {
		t.Fatalf("ReadBlockReactionToken mismatch: got=%q winner=%q err=%v", got, winner, err)
	}
	if _, err := ReadToken(path); err == nil {
		t.Fatal("ReadToken unexpectedly accepted prefixed block-reaction token file")
	}

	// Bare 64-hex token file (e.g., owner/observer/delivery) MUST be rejected without auto-prefixing.
	barePath := filepath.Join(dir, "bare.token")
	if _, err := CreateTokenExclusive(barePath); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadBlockReactionToken(barePath); err == nil {
		t.Fatal("ReadBlockReactionToken unexpectedly accepted bare 64-hex token file")
	}
	upperPath := filepath.Join(dir, "upper.token")
	if err := os.WriteFile(upperPath, []byte(BlockReactionTokenPrefix+strings.Repeat("A", 64)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadBlockReactionToken(upperPath); err == nil {
		t.Fatal("ReadBlockReactionToken unexpectedly accepted uppercase hex token")
	}
}
