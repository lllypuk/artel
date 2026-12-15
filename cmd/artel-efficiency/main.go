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
)

const cliUsage = `Usage: artel-efficiency [analyze] [flags] [PATH ...]

Offline efficiency analyzer for saved Artel CLI metrics and review histories.
Reads only local files; never opens SQLite, never connects to arteld, never runs models or revmux.

Flags:
  --input PATH           Saved JSON report, bundle manifest (artel_efficiency_bundle_v1),
                         summary table (.psv/.txt), or directory (repeatable)
  --summary-table PATH   Pipe-delimited compact request summary table (repeatable)
  --format FORMAT        Output format: text (default), markdown, or json
  --title TITLE          Optional report title override
  --output PATH          Optional output file path (defaults to stdout)
  --version              Print version and exit
  --help, -h             Show this help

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
			return writeAll(out, []byte("artel-efficiency 0.1.0-dev\n"))
		}
	}
	if len(args) > 0 && args[0] == "analyze" {
		args = args[1:]
	}
	return runAnalyze(args, out, errOut)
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
		return writeAll(out, []byte("artel-efficiency 0.1.0-dev\n"))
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
