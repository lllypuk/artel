package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/efficiency"
)

func TestCLIContractAndExitCodes(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"--help"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "artel-efficiency") {
		t.Fatalf("--help failed: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"--version"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "artel-efficiency") {
		t.Fatalf("--version failed: code=%d out=%q", code, out.String())
	}

	// Missing input -> exit 2.
	out.Reset()
	errOut.Reset()
	if code := run([]string{}, &out, &errOut); code != 2 || errOut.Len() == 0 {
		t.Fatalf("expected exit 2 with no args, got code=%d err=%q", code, errOut.String())
	}

	// Invalid format -> exit 2.
	out.Reset()
	errOut.Reset()
	if code := run([]string{"--format", "yaml", "--input", "x.json"}, &out, &errOut); code != 2 {
		t.Fatalf("expected exit 2 on invalid format, got %d", code)
	}

	// Missing file -> exit 1.
	out.Reset()
	errOut.Reset()
	if code := run([]string{"--input", filepath.Join(t.TempDir(), "missing.json")}, &out, &errOut); code != 1 || errOut.Len() == 0 {
		t.Fatalf("expected exit 1 on missing file, got code=%d err=%q", code, errOut.String())
	}
}

func TestCLISummaryTableFormatsAndANSISanitization(t *testing.T) {
	dir := t.TempDir()
	// Include an ANSI escape sequence in label to prove text/markdown sanitization.
	psv := filepath.Join(dir, "sample.psv")
	content := "Тест \x1b[31mкрасный\x1b[0m | закрыт | 1 | 0 | 2,1000,800 | 1,4000,3500\n"
	if err := os.WriteFile(psv, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	// Text format strips ANSI escapes cleanly.
	var out, errOut bytes.Buffer
	if code := run([]string{"analyze", "--summary-table", psv, "--format", "text"}, &out, &errOut); code != 0 {
		t.Fatalf("analyze text failed: code=%d err=%s", code, errOut.String())
	}
	if strings.Contains(out.String(), "\x1b[") {
		t.Fatalf("ANSI escape leaked into text output: %q", out.String())
	}
	if !strings.Contains(out.String(), "Тест красный") {
		t.Fatalf("expected sanitized label in output: %s", out.String())
	}

	// JSON format writes valid AnalysisReport to --output file.
	jsonOut := filepath.Join(dir, "report.json")
	out.Reset()
	errOut.Reset()
	if code := run([]string{"--summary-table", psv, "--format", "json", "--output", jsonOut}, &out, &errOut); code != 0 {
		t.Fatalf("analyze json --output failed: code=%d err=%s", code, errOut.String())
	}
	if out.Len() != 0 {
		t.Fatalf("expected empty stdout when --output is used, got %q", out.String())
	}
	// #nosec G304 -- Test reads the temporary output file it just created inside t.TempDir().
	raw, err := os.ReadFile(jsonOut)
	if err != nil {
		t.Fatal(err)
	}
	var parsed efficiency.AnalysisReport
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("invalid JSON written to --output: %v", err)
	}
	if parsed.Totals.Usage.ACPTurns != 3 || parsed.Totals.Usage.TotalTokens.Total == nil || *parsed.Totals.Usage.TotalTokens.Total != 5000 {
		t.Fatalf("unexpected parsed totals: %+v", parsed.Totals.Usage)
	}
}
