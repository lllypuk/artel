package worktree

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/local"
)

func runTestGitDiffRepo(t *testing.T, dir string, args ...string) string {
	t.Helper()
	gitBin, err := local.ResolveTrustedGitBinary()
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G204 -- test runs trusted git against t.TempDir().
	cmd := exec.CommandContext(t.Context(), gitBin, append([]string{"-C", dir}, args...)...)
	cmd.Env = []string{
		"PATH=" + local.TrustedSystemPATH,
		"HOME=" + t.TempDir(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@local",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@local",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestInspectRevisionRangePatchHidesSensitiveRenamesSanitizesEscAndTruncates(t *testing.T) {
	repo := t.TempDir()
	runTestGitDiffRepo(t, repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("SECRET_TOKEN=super-secret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGitDiffRepo(t, repo, "add", "app.go", ".env")
	runTestGitDiffRepo(t, repo, "commit", "-m", "base")
	baseSHA := runTestGitDiffRepo(t, repo, "rev-parse", "HEAD")

	// Commit changes:
	// 1. Safe file with an embedded ANSI ESC sequence (must be escaped, no raw 0x1b).
	// 2. Rename .env -> public_copy.txt (must be hidden so secret content never leaks via rename!).
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\nconst msg = \"\x1b[31mred\"\n"+strings.Repeat("// pad\n", 40)), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGitDiffRepo(t, repo, "mv", ".env", "public_copy.txt")
	runTestGitDiffRepo(t, repo, "add", "app.go")
	runTestGitDiffRepo(t, repo, "commit", "-m", "change")
	headSHA := runTestGitDiffRepo(t, repo, "rev-parse", "HEAD")

	commonDir := runTestGitDiffRepo(t, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if resolved, err := filepath.EvalSymlinks(commonDir); err == nil {
		commonDir = resolved
	}

	m := Manager{}
	// 1. Normal bounded patch: safe file included, ESC escaped, renamed .env hidden.
	res := m.InspectRevisionRangePatch(t.Context(), repo, commonDir, baseSHA, headSHA, 0)
	if !res.Available || res.HiddenCount != 1 || res.ChangedFiles != 2 || res.Truncated {
		t.Fatalf("unexpected diff result: avail=%v hidden=%d changed=%d trunc=%v reason=%q",
			res.Available, res.HiddenCount, res.ChangedFiles, res.Truncated, res.UnavailableReason)
	}
	if strings.Contains(res.Patch, "super-secret-value") || strings.Contains(res.Patch, "public_copy.txt") {
		t.Fatalf("renamed sensitive file leaked into patch:\n%s", res.Patch)
	}
	if strings.ContainsRune(res.Patch, '\x1b') || !strings.Contains(res.Patch, `\x1b`) {
		t.Fatalf("expected raw ESC to be escaped in patch:\n%s", res.Patch)
	}

	// 2. Small byte cap forces truncated=true and strictly obeys sanitized output byte limit even with ESC expansion.
	small := m.InspectRevisionRangePatch(t.Context(), repo, commonDir, baseSHA, headSHA, 120)
	if !small.Available || !small.Truncated || len(small.Patch) == 0 || len(small.Patch) > 120 {
		t.Fatalf("expected truncated patch <=120B, got len=%d %+v", len(small.Patch), small)
	}

	// 3. Repository mismatch rejected cleanly.
	mismatch := m.InspectRevisionRangePatch(t.Context(), repo, filepath.Join(t.TempDir(), ".git"), baseSHA, headSHA, 0)
	if mismatch.Available || mismatch.UnavailableReason != "repository_mismatch" {
		t.Fatalf("expected repository_mismatch, got %+v", mismatch)
	}
}

func mustWriteDiffTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestInspectRevisionRangePatchDefeatsPathspecGlobCopyHarderFileToDirAndLatin1(t *testing.T) {
	repo := t.TempDir()
	runTestGitDiffRepo(t, repo, "init", "-b", "main")
	mustWriteDiffTestFile(t, filepath.Join(repo, ".env"), []byte("UNCHANGED_SECRET=top-secret-42\n"))
	mustWriteDiffTestFile(t, filepath.Join(repo, "foo"), []byte("old foo file\n"))
	mustWriteDiffTestFile(t, filepath.Join(repo, "notes.txt"), []byte("header\n"))
	runTestGitDiffRepo(t, repo, "add", ".")
	runTestGitDiffRepo(t, repo, "commit", "-m", "base")
	baseSHA := runTestGitDiffRepo(t, repo, "rev-parse", "HEAD")

	// 1. Copy UNCHANGED .env -> public_copy.txt (tests --find-copies-harder).
	mustWriteDiffTestFile(t, filepath.Join(repo, "public_copy.txt"), []byte("UNCHANGED_SECRET=top-secret-42\n"))
	// 2. Literal '*' filename alongside modified '.env.local' (tests :(literal) pathspecs).
	mustWriteDiffTestFile(t, filepath.Join(repo, "*"), []byte("literal star content\n"))
	mustWriteDiffTestFile(t, filepath.Join(repo, ".env.local"), []byte("LOCAL_SECRET=must-stay-hidden\n"))
	// 3. File-to-directory replacement: foo -> foo/.env + foo/ok.txt (tests :(literal,exclude)).
	if err := os.Remove(filepath.Join(repo, "foo")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, "foo"), 0o700); err != nil {
		t.Fatal(err)
	}
	mustWriteDiffTestFile(t, filepath.Join(repo, "foo", ".env"), []byte("DIR_SECRET=nested-hidden\n"))
	mustWriteDiffTestFile(t, filepath.Join(repo, "foo", "ok.txt"), []byte("safe nested ok\n"))
	// 4. Invalid interior Latin-1 byte followed by valid diff lines + heavy ESC expansion cap check.
	notesBody := append([]byte("header\n"), append([]byte{0xff, '\n'}, []byte("AFTER_LATIN1_STILL_VISIBLE\n"+strings.Repeat("\x1b", 60)+"\n")...)...)
	mustWriteDiffTestFile(t, filepath.Join(repo, "notes.txt"), notesBody)
	runTestGitDiffRepo(t, repo, "add", ".")
	runTestGitDiffRepo(t, repo, "commit", "-m", "adversarial")
	headSHA := runTestGitDiffRepo(t, repo, "rev-parse", "HEAD")

	commonDir := runTestGitDiffRepo(t, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if resolved, err := filepath.EvalSymlinks(commonDir); err == nil {
		commonDir = resolved
	}
	m := Manager{}
	res := m.InspectRevisionRangePatch(t.Context(), repo, commonDir, baseSHA, headSHA, 0)
	if !res.Available || res.HiddenCount != 3 || res.Truncated {
		t.Fatalf("unexpected adversarial diff result: avail=%v hidden=%d changed=%d trunc=%v reason=%q",
			res.Available, res.HiddenCount, res.ChangedFiles, res.Truncated, res.UnavailableReason)
	}
	for _, secret := range []string{"top-secret-42", "must-stay-hidden", "nested-hidden", "public_copy.txt"} {
		if strings.Contains(res.Patch, secret) {
			t.Fatalf("secret %q leaked into patch:\n%s", secret, res.Patch)
		}
	}
	for _, want := range []string{"literal star content", "safe nested ok", "AFTER_LATIN1_STILL_VISIBLE", `\xff`} {
		if !strings.Contains(res.Patch, want) {
			t.Fatalf("expected %q in patch:\n%s", want, res.Patch)
		}
	}
	// Escape-heavy cap: sanitized output MUST strictly stay <= capBytes and set Truncated=true!
	capped := m.InspectRevisionRangePatch(t.Context(), repo, commonDir, baseSHA, headSHA, 300)
	if !capped.Available || !capped.Truncated || len(capped.Patch) > 300 {
		t.Fatalf("sanitized cap violated: len=%d trunc=%v avail=%v", len(capped.Patch), capped.Truncated, capped.Available)
	}
}

func TestSanitizeAndCapDiffStreamEnforcesPostExpansionByteLimit(t *testing.T) {
	// Raw input is 6 bytes ("a\x1b\x1b\x1b\x1bb"), which expands to 1 + 4*4 + 1 = 18 bytes.
	// With a 10-byte cap (between raw 6B and escaped 18B), output MUST stop cleanly at
	// complete escape sequences ("a\x1b\x1b" = 9 bytes <= 10) and report truncated=true!
	out, truncated, err := sanitizeAndCapDiffStream(strings.NewReader("a\x1b\x1b\x1b\x1bb"), 10)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated || out != `a\x1b\x1b` || len(out) > 10 {
		t.Fatalf("expected truncated=true out=%q (len<=10), got truncated=%v out=%q (len=%d)", `a\x1b\x1b`, truncated, out, len(out))
	}
}
