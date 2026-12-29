// artel-efficiency performs strictly offline read-only analysis over saved
// Artel CLI reports (`artelctl stats`, `artelctl requests reviews`,
// `artelctl requests transitions`) and compact summary tables.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lllypuk/artel/internal/efficiency"
	"github.com/lllypuk/artel/internal/version"
)

const cliUsage = `Usage:
  artel-efficiency [analyze] [flags] [PATH ...]
  artel-efficiency pilot --manifest PATH [--format text|markdown|json] [--output PATH]

Offline efficiency analyzer for saved Artel CLI metrics, review histories, and token-utility pilot manifests.
Reads only local files; never opens SQLite, never connects to arteld, never runs models or revmux.

Analyze flags:
  --input PATH           Saved JSON report, bundle manifest (artel_efficiency_bundle_v1),
                         summary table (.psv/.txt), or directory (repeatable)
  --summary-table PATH   Pipe-delimited compact request summary table (repeatable)
  --format FORMAT        Output format: text (default), markdown, or json
  --title TITLE          Optional report title override
  --output PATH          Optional output file path (defaults to stdout)
  --version              Print version and exit
  --help, -h             Show this help

Pilot flags (artel-efficiency pilot):
  --manifest PATH        Pre-registered pilot manifest JSON (artel_token_utility_pilot_v1)
  --format FORMAT        Output format: text (default), markdown, or json
  --output PATH          Optional output file path (defaults to stdout)

Exit codes:
  0  Success
  1  File I/O, JSON/schema validation, or analysis error
  2  Invalid CLI flags or arguments`

type multiFlag []string

func (m *multiFlag) String() string {
	return strings.Join(*m, ",")
}

func (m *multiFlag) Set(v string) error {
	if strings.TrimSpace(v) == "" {
		return errors.New("path must be non-empty")
	}
	*m = append(*m, v)
	return nil
}

func run(args []string, out, errOut io.Writer) int {
	if len(args) == 1 {
		switch args[0] {
		case "--help", "-h":
			return writeAll(out, []byte(cliUsage+"\n"))
		case "--version":
			return writeAll(out, []byte("artel-efficiency "+version.Release+"\n"))
		}
	}
	if len(args) > 0 {
		switch args[0] {
		case "analyze":
			return runAnalyze(args[1:], out, errOut)
		case "pilot":
			return runPilot(args[1:], out, errOut)
		}
	}
	return runAnalyze(args, out, errOut)
}

func runPilot(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("artel-efficiency pilot", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var manifestPath, format, outputPath string
	fs.StringVar(&manifestPath, "manifest", "", "pilot manifest JSON path (artel_token_utility_pilot_v1)")
	fs.StringVar(&format, "format", "text", "output format: text, markdown, or json")
	fs.StringVar(&outputPath, "output", "", "optional output file path")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeAll(out, []byte(cliUsage+"\n"))
		}
		_, _ = fmt.Fprintf(errOut, "artel-efficiency pilot: invalid flags: %v\n", err)
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintln(errOut, "artel-efficiency pilot: unexpected positional arguments (use --manifest PATH)")
		return 2
	}
	if strings.TrimSpace(manifestPath) == "" {
		_, _ = fmt.Fprintln(errOut, "artel-efficiency pilot: --manifest PATH is required")
		return 2
	}
	switch format {
	case "text", "markdown", "json":
	default:
		_, _ = fmt.Fprintf(errOut, "artel-efficiency pilot: invalid --format %q (expected text, markdown, or json)\n", format)
		return 2
	}

	loaded, err := efficiency.LoadPilotManifest(manifestPath)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel-efficiency pilot: load failed: %s\n", efficiency.SanitizeDiagnostic(err.Error()))
		return 1
	}
	report, err := efficiency.AnalyzePilot(loaded)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel-efficiency pilot: analyze failed: %s\n", efficiency.SanitizeDiagnostic(err.Error()))
		return 1
	}
	rendered, err := renderPilotFormat(report, format)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel-efficiency pilot: render failed: %s\n", efficiency.SanitizeDiagnostic(err.Error()))
		return 1
	}
	if outputPath != "" {
		clean := filepath.Clean(outputPath)
		if err := writePilotOutputAtomic(clean, rendered, loaded.InputPaths); err != nil {
			_, _ = fmt.Fprintf(errOut, "artel-efficiency pilot: %s\n", efficiency.SanitizeDiagnostic(err.Error()))
			return 1
		}
		return 0
	}
	return writeAll(out, rendered)
}

func writePilotOutputAtomic(outputPath string, data []byte, inputPaths []string) error {
	if err := ensureOutputNotInput(outputPath, inputPaths); err != nil {
		return err
	}
	if linfo, err := os.Lstat(outputPath); err == nil && linfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write output through symlink %s", outputPath)
	}
	dir := filepath.Dir(outputPath)
	tmp, err := os.CreateTemp(dir, ".artel-efficiency-out-*")
	if err != nil {
		return fmt.Errorf("write output failed: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write output failed: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write output failed: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write output failed: %w", err)
	}
	if err := ensureOutputNotInput(outputPath, inputPaths); err != nil {
		return err
	}
	if linfo, err := os.Lstat(outputPath); err == nil && linfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write output through symlink %s", outputPath)
	}
	if err := os.Rename(tmpName, outputPath); err != nil {
		return fmt.Errorf("write output failed: %w", err)
	}
	cleanup = false
	return nil
}

func ensureOutputNotInput(outputPath string, inputPaths []string) error {
	outInfo, outStatErr := os.Stat(outputPath)
	outLInfo, outLStatErr := os.Lstat(outputPath)
	outResolved, outResErr := filepath.EvalSymlinks(outputPath)
	for _, in := range inputPaths {
		if in == outputPath {
			return fmt.Errorf("refusing to overwrite input file %s", outputPath)
		}
		if outResErr == nil && outResolved != "" {
			if inResolved, err := filepath.EvalSymlinks(in); err == nil && outResolved == inResolved {
				return fmt.Errorf("refusing to overwrite input file %s (alias of %s)", outputPath, in)
			}
		}
		inInfo, inStatErr := os.Stat(in)
		if inStatErr == nil {
			if outStatErr == nil && os.SameFile(outInfo, inInfo) {
				return fmt.Errorf("refusing to overwrite input file %s", outputPath)
			}
			if outLStatErr == nil && os.SameFile(outLInfo, inInfo) {
				return fmt.Errorf("refusing to overwrite input file %s", outputPath)
			}
		}
	}
	return nil
}

func renderPilotFormat(report *efficiency.PilotReport, format string) ([]byte, error) {
	switch format {
	case "text":
		return []byte(efficiency.FormatPilotText(report)), nil
	case "markdown":
		return []byte(efficiency.FormatPilotMarkdown(report)), nil
	case "json":
		return efficiency.FormatPilotJSON(report)
	default:
		return nil, fmt.Errorf("unsupported format %q", format)
	}
}

func runAnalyze(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("artel-efficiency", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var inputs multiFlag
	var summaryTables multiFlag
	var format, title, outputPath string
	var showVersion bool

	fs.Var(&inputs, "input", "saved report, bundle, summary table, or directory")
	fs.Var(&summaryTables, "summary-table", "pipe-delimited compact request summary table")
	fs.StringVar(&format, "format", "text", "output format: text, markdown, or json")
	fs.StringVar(&title, "title", "", "optional report title")
	fs.StringVar(&outputPath, "output", "", "optional output file path")
	fs.BoolVar(&showVersion, "version", false, "print version")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeAll(out, []byte(cliUsage+"\n"))
		}
		_, _ = fmt.Fprintf(errOut, "artel-efficiency: invalid flags: %v\n", err)
		return 2
	}
	if showVersion {
		return writeAll(out, []byte("artel-efficiency "+version.Release+"\n"))
	}
	for _, pos := range fs.Args() {
		if strings.TrimSpace(pos) == "" {
			_, _ = fmt.Fprintln(errOut, "artel-efficiency: positional path must be non-empty")
			return 2
		}
		inputs = append(inputs, pos)
	}
	if len(inputs) == 0 && len(summaryTables) == 0 {
		_, _ = fmt.Fprintln(errOut, "artel-efficiency: expected at least one --input, --summary-table, or PATH (use --help for usage)")
		return 2
	}
	switch format {
	case "text", "markdown", "json":
	default:
		_, _ = fmt.Fprintf(errOut, "artel-efficiency: invalid --format %q (expected text, markdown, or json)\n", format)
		return 2
	}

	ds, err := efficiency.Load(efficiency.LoadOptions{
		Inputs:        inputs,
		SummaryTables: summaryTables,
		Title:         title,
	})
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel-efficiency: load failed: %v\n", err)
		return 1
	}
	report, err := efficiency.Analyze(ds)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel-efficiency: analyze failed: %v\n", err)
		return 1
	}

	rendered, err := renderFormat(report, format)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel-efficiency: render failed: %v\n", err)
		return 1
	}
	if outputPath != "" {
		clean := filepath.Clean(outputPath)
		if err := os.WriteFile(clean, rendered, 0o600); err != nil {
			_, _ = fmt.Fprintf(errOut, "artel-efficiency: write output failed: %v\n", err)
			return 1
		}
		return 0
	}
	return writeAll(out, rendered)
}

func renderFormat(report *efficiency.AnalysisReport, format string) ([]byte, error) {
	switch format {
	case "text":
		return []byte(efficiency.FormatText(report)), nil
	case "markdown":
		return []byte(efficiency.FormatMarkdown(report)), nil
	case "json":
		return efficiency.FormatJSON(report)
	default:
		return nil, fmt.Errorf("unsupported format %q", format)
	}
}

func writeAll(w io.Writer, data []byte) int {
	if _, err := w.Write(data); err != nil {
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
