package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const statusUsageText = `Использование: artel status [--all] [--closed recent|all] [--json] [--root PATH] [--endpoint URL] [--token-file PATH]

Показывает краткую сводку задач с короткими номерами #N.
Внутри привязанного Git-репозитория по умолчанию фильтрует по текущему проекту; --all показывает все проекты.`

func statusCmd(args []string, out, errOut io.Writer) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		_, _ = fmt.Fprintln(out, statusUsageText)
		return 0
	}
	fs := flag.NewFlagSet("artel status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	showAll := fs.Bool("all", false, "show tasks across all projects")
	asJSON := fs.Bool("json", false, "JSON output")
	closed := fs.String("closed", store.ClosedFilterRecent, "closed filter: recent or all")
	root := fs.String("root", "", "git repository directory")
	endpoint := fs.String("endpoint", strings.TrimSpace(os.Getenv("ARTEL_ENDPOINT")), "local daemon URL")
	tokenFile := fs.String("token-file", strings.TrimSpace(os.Getenv("ARTEL_TOKEN_FILE")), "owner token file")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(errOut, "artel status: некорректные аргументы (используйте artel status --help)")
		return 2
	}
	if *closed != store.ClosedFilterRecent && *closed != store.ClosedFilterAll {
		_, _ = fmt.Fprintln(errOut, "artel status: --closed должен быть recent или all")
		return 2
	}
	if *endpoint != "" && local.Endpoint(*endpoint) != nil {
		_, _ = fmt.Fprintln(errOut, "artel status: некорректный --endpoint")
		return 2
	}

	ctx := context.Background()
	client, state, err := probeDaemon(ctx, *endpoint, *tokenFile)
	if state != daemonReady {
		_, _ = fmt.Fprintf(errOut, "artel status: %v\n", err)
		return 1
	}
	defer client.close()

	q := url.Values{}
	q.Set("closed", *closed)
	scopeLabel := "все проекты"
	if !*showAll {
		dir := *root
		if dir == "" {
			dir, _ = os.Getwd()
		}
		if dir != "" {
			if gitInfo, gErr := inspectLocalGitRepo(ctx, dir); gErr == nil {
				if projects, pErr := client.listProjects(ctx); pErr == nil {
					if proj, ok := findProjectByRoot(projects, gitInfo.root); ok {
						q.Set("project_id", proj.ID)
						scopeLabel = proj.Name
					}
				}
			}
		}
	}

	var report store.KanbanTasksReport
	if err := client.getJSON(ctx, "/v1/kanban/tasks?"+q.Encode(), &report); err != nil {
		_, _ = fmt.Fprintf(errOut, "artel status: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return 1
		}
		return 0
	}
	return printStatusText(out, report, scopeLabel, *closed)
}

func printStatusText(out io.Writer, report store.KanbanTasksReport, scopeLabel, closed string) int {
	closedLbl := "7д"
	if closed == store.ClosedFilterAll {
		closedLbl = "все"
	}
	_, _ = fmt.Fprintf(out, "Artel — %s (закрытые: %s, задач: %d)\n", scopeLabel, closedLbl, len(report.Tasks))
	if len(report.Tasks) == 0 {
		_, _ = fmt.Fprintln(out, "  Задач нет.")
		return 0
	}
	seenReq := make(map[string]bool, len(report.Tasks))
	for _, t := range report.Tasks {
		if seenReq[t.RequestID] {
			continue
		}
		seenReq[t.RequestID] = true
		num := t.RequestID
		if t.RequestShortID > 0 {
			num = fmt.Sprintf("#%d", t.RequestShortID)
		}
		goal := strings.ReplaceAll(strings.TrimSpace(t.RequestGoal), "\n", " ")
		if len(goal) > 72 {
			goal = goal[:69] + "..."
		}
		_, _ = fmt.Fprintf(out, "  %-6s [%-12s] %-16s %s\n", num, statusStageLabelRU(t), t.ProjectName, goal)
	}
	return 0
}

func statusStageLabelRU(t store.KanbanTaskItem) string {
	switch t.BoardStage {
	case "waiting":
		return "ожидание"
	case "development":
		return "разработка"
	case "review":
		return "ревью"
	case "testing":
		return "проверка"
	case "delivery":
		return "поставка"
	case "done":
		return "готово"
	case "closed_external":
		return "закрыт извне"
	case "rejected":
		return "отклонён"
	default:
		return t.RequestState
	}
}
