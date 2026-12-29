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

	// 2. Small byte cap forces truncated=true with valid UTF-8.
	small := m.InspectRevisionRangePatch(t.Context(), repo, commonDir, baseSHA, headSHA, 120)
	if !small.Available || !small.Truncated || len(small.Patch) == 0 {
		t.Fatalf("expected truncated patch under 120B cap, got %+v", small)
	}

	// 3. Repository mismatch rejected cleanly.
	mismatch := m.InspectRevisionRangePatch(t.Context(), repo, filepath.Join(t.TempDir(), ".git"), baseSHA, headSHA, 0)
	if mismatch.Available || mismatch.UnavailableReason != "repository_mismatch" {
		t.Fatalf("expected repository_mismatch, got %+v", mismatch)
	}
}
