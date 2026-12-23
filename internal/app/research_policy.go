package app

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

// CodexResearchPolicyHeaderTOML is the baseline read-only Codex permission
// profile header generated for native Codex research policies.
const CodexResearchPolicyHeaderTOML = "default_permissions = \"artel-research\"\napproval_policy = \"never\"\n\n[permissions.artel-research.filesystem]\n\":minimal\" = \"read\"\n\":workspace_roots\" = \"read\"\n\n[permissions.artel-research.network]\nenabled = false\n"

// TOMLBasicString encodes s as a TOML basic double-quoted string.
func TOMLBasicString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// RenderCodexResearchPolicyTOML renders a complete Codex native research policy
// TOML pinning mainCheckout as untrusted.
func RenderCodexResearchPolicyTOML(mainCheckout string) string {
	return CodexResearchPolicyHeaderTOML + "\n[projects." + TOMLBasicString(mainCheckout) + "]\ntrust_level = \"untrusted\"\n"
}

// IsCodexNativeResearchProfile reports whether r follows the Codex native
// research profile contract based on profile structure (adapter command,
// .codex/config.toml policy path, or permission-profile sandbox option) rather
// than inspecting policy file contents.
func IsCodexNativeResearchProfile(r acp.ResearchConfig) bool {
	if r.EffectiveMode() != acp.ResearchNative || r.Profile == nil {
		return false
	}
	if adapter := acp.SafeCommandAdapter(r.Profile.Command); adapter != nil && *adapter == "codex" {
		return true
	}
	if r.Profile.Home != "" && r.PolicyFile != "" &&
		filepath.Clean(r.PolicyFile) == filepath.Join(filepath.Clean(r.Profile.Home), ".codex", "config.toml") {
		return true
	}
	if r.SandboxOption != nil && r.SandboxOption.ID == "mode" &&
		strings.HasPrefix(r.SandboxOption.Value, "permission-profile:") {
		return true
	}
	return false
}

func isCanonicalMainCheckoutForCommonDir(cand, commonDir string) bool {
	if cand == "" || commonDir == "" {
		return false
	}
	cand = filepath.Clean(cand)
	commonDir = filepath.Clean(commonDir)
	if !filepath.IsAbs(cand) || local.CheckNoSymlinks(cand) != nil {
		return false
	}
	info, err := os.Lstat(cand)
	if err != nil || !info.IsDir() {
		return false
	}
	resolved, err := filepath.EvalSymlinks(cand)
	if err != nil || resolved != cand {
		return false
	}
	if cand == commonDir || within(commonDir, cand) {
		return false
	}
	dotGit := filepath.Join(cand, ".git")
	dotInfo, err := os.Lstat(dotGit)
	if err != nil {
		return false
	}
	if dotInfo.IsDir() {
		return dotGit == commonDir
	}
	if !dotInfo.Mode().IsRegular() {
		return false
	}
	target, ok := local.ReadGitDirPointer(cand)
	if !ok || local.CheckNoSymlinks(target) != nil {
		return false
	}
	evalTarget, err := filepath.EvalSymlinks(target)
	return err == nil && filepath.Clean(evalTarget) == commonDir
}

// CanonicalMainCheckoutPath verifies and returns the canonical Git main
// checkout directory corresponding to repoCommonDir, rejecting metadata
// directories and linked worktrees.
func CanonicalMainCheckoutPath(projectRoot, repoCommonDir, mainWorktreeRoot string) (string, bool) {
	if projectRoot == "" || repoCommonDir == "" {
		return "", false
	}
	commonDir := filepath.Clean(repoCommonDir)
	candidates := []string{mainWorktreeRoot, projectRoot}
	if filepath.Base(commonDir) == ".git" {
		if parent := filepath.Dir(commonDir); parent != "" && parent != "/" {
			candidates = append(candidates, parent)
		}
	}
	for _, cand := range candidates {
		if isCanonicalMainCheckoutForCommonDir(cand, commonDir) {
			return filepath.Clean(cand), true
		}
	}
	return "", false
}

// ValidateNativeResearchPolicyFile enforces the shared CLI/daemon policy file
// contract: every native research profile requires a symlink-free, single-link,
// non-empty 0600 policy file, and Codex native profiles additionally require a
// valid [projects."<mainCheckout>"] trust_level = "untrusted" entry for the
// target canonical main checkout.
func ValidateNativeResearchPolicyFile(r acp.ResearchConfig, mainCheckout string) error {
	if r.PolicyFile == "" || local.CheckNoSymlinks(r.PolicyFile) != nil {
		return domain.Conflict("research policy file path must be canonical and free of symlinks")
	}
	data, err := local.ReadSingleLinkPrivateFile(r.PolicyFile)
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return domain.Conflict("trusted research policy file is unavailable, empty, or unsafe")
	}
	if !IsCodexNativeResearchProfile(r) {
		return nil
	}
	if mainCheckout == "" {
		return domain.Conflict("cannot verify Codex native research policy untrusted-project entry without an identified canonical Git main checkout")
	}
	if !HasCodexUntrustedProjectPolicyEntry(data, mainCheckout) {
		return domain.Conflict("Codex native research policy file is missing trust_level = \"untrusted\" entry for the target canonical main checkout")
	}
	return nil
}

const (
	tomlStateNormal = iota
	tomlStateMultiBasic
	tomlStateMultiLiteral
)

func stripTOMLComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			switch c {
			case '\\':
				escaped = true
			case '"':
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return strings.TrimSpace(line[:i])
		}
	}
	return strings.TrimSpace(line)
}

func splitTOMLKeyValue(line string) (string, string, bool) {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			switch c {
			case '\\':
				escaped = true
			case '"':
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return "", "", false
		case '=':
			return strings.TrimSpace(line[:i]), strings.TrimSpace(line[i+1:]), true
		}
	}
	return "", "", false
}

func scanTOMLMultiBasic(s string, i int, state *int) int {
	for i < len(s) {
		if s[i] == '\\' {
			i += 2
			continue
		}
		if i+2 < len(s) && s[i] == '"' && s[i+1] == '"' && s[i+2] == '"' {
			extra := 0
			for extra < 2 && i+3+extra < len(s) && s[i+3+extra] == '"' {
				extra++
			}
			*state = tomlStateNormal
			return i + 3 + extra
		}
		i++
	}
	return len(s)
}

func scanTOMLMultiLiteral(s string, i int, state *int) int {
	for i < len(s) {
		if i+2 < len(s) && s[i] == '\'' && s[i+1] == '\'' && s[i+2] == '\'' {
			extra := 0
			for extra < 2 && i+3+extra < len(s) && s[i+3+extra] == '\'' {
				extra++
			}
			*state = tomlStateNormal
			return i + 3 + extra
		}
		i++
	}
	return len(s)
}

func scanTOMLSingleString(s string, i int, quote byte) (int, bool) {
	escaped := false
	for i < len(s) {
		c := s[i]
		if quote == '"' && escaped {
			escaped = false
			i++
			continue
		}
		if quote == '"' && c == '\\' {
			escaped = true
			i++
			continue
		}
		if c == quote {
			return i + 1, true
		}
		i++
	}
	return len(s), false
}

func scanTOMLQuotedToken(s string, i int, quote byte, multiState int, state *int) (int, bool) {
	if i+2 < len(s) && s[i+1] == quote && s[i+2] == quote {
		*state = multiState
		return i + 3, true
	}
	return scanTOMLSingleString(s, i+1, quote)
}

func advanceTOMLState(s string, state, bracketDepth *int) bool {
	for i := 0; i < len(s); {
		switch *state {
		case tomlStateMultiBasic:
			i = scanTOMLMultiBasic(s, i, state)
			continue
		case tomlStateMultiLiteral:
			i = scanTOMLMultiLiteral(s, i, state)
			continue
		}
		switch s[i] {
		case '#':
			return true
		case '"':
			next, ok := scanTOMLQuotedToken(s, i, '"', tomlStateMultiBasic, state)
			if !ok {
				return false
			}
			i = next
		case '\'':
			next, ok := scanTOMLQuotedToken(s, i, '\'', tomlStateMultiLiteral, state)
			if !ok {
				return false
			}
			i = next
		case '[', '{':
			*bracketDepth++
			i++
		case ']', '}':
			*bracketDepth--
			if *bracketDepth < 0 {
				return false
			}
			i++
		default:
			i++
		}
	}
	return true
}

type tomlPolicyScan struct {
	wantBasic      string
	wantLiteral    string
	state          int
	bracketDepth   int
	inSection      bool
	sectionMatches int
	trustCount     int
	trustUntrusted bool
}

func (p *tomlPolicyScan) processLine(rawLine string) bool {
	if p.state != tomlStateNormal || p.bracketDepth > 0 {
		return advanceTOMLState(rawLine, &p.state, &p.bracketDepth)
	}
	trimmed := strings.TrimSpace(rawLine)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return true
	}
	if strings.HasPrefix(trimmed, "[") {
		header := stripTOMLComment(trimmed)
		if !strings.HasSuffix(header, "]") {
			return false
		}
		p.inSection = header == p.wantBasic || (p.wantLiteral != "" && header == p.wantLiteral)
		if p.inSection {
			p.sectionMatches++
		}
		return true
	}
	key, rawVal, ok := splitTOMLKeyValue(trimmed)
	if !ok || !advanceTOMLState(rawVal, &p.state, &p.bracketDepth) {
		return false
	}
	if p.inSection && key == "trust_level" {
		p.trustCount++
		if p.state == tomlStateNormal && p.bracketDepth == 0 {
			val := stripTOMLComment(rawVal)
			p.trustUntrusted = val == `"untrusted"` || val == `'untrusted'`
		} else {
			p.trustUntrusted = false
		}
	}
	return true
}

// HasCodexUntrustedProjectPolicyEntry conservatively verifies that data
// declares exactly one [projects."<mainCheckout>"] section containing exactly
// one trust_level = "untrusted" assignment outside multiline strings/arrays.
func HasCodexUntrustedProjectPolicyEntry(data []byte, mainCheckout string) bool {
	if mainCheckout == "" {
		return false
	}
	scan := tomlPolicyScan{
		wantBasic: "[projects." + TOMLBasicString(mainCheckout) + "]",
	}
	if !strings.ContainsAny(mainCheckout, "'\r\n") {
		scan.wantLiteral = "[projects.'" + mainCheckout + "']"
	}
	for rawLine := range strings.SplitSeq(string(data), "\n") {
		if !scan.processLine(rawLine) {
			return false
		}
	}
	return scan.state == tomlStateNormal && scan.bracketDepth == 0 && scan.sectionMatches == 1 && scan.trustCount == 1 && scan.trustUntrusted
}
