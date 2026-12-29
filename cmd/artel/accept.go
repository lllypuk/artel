package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

const acceptUsageText = `Использование: artel accept N [--root PATH] [--endpoint URL] [--token-file PATH]

Строго read-only команда: проверяет локальный Git-репозиторий (совпадение репо,
чистоту рабочего дерева, наличие объектов ревизии, соотношение с HEAD) и печатает
точную Git-команду слияния по полному неизменяемому SHA.
Никогда не изменяет checkout, не пишет .git/index и не делает git push.`

func runReadOnlyGitNoLock(ctx context.Context, dir string, gitArgs ...string) (string, error) {
	gCtx, cancel := context.WithTimeout(ctx, artelGitTimeout)
	defer cancel()
	gitPath, err := local.ResolveTrustedGitBinary()
	if err != nil {
		return "", err
	}
	args := append([]string{"-C", dir}, gitArgs...)
	// #nosec G204 -- gitPath comes from local.ResolveTrustedGitBinary() with read-only args and GIT_OPTIONAL_LOCKS=0.
	cmd := exec.CommandContext(gCtx, gitPath, args...)
	cmd.Env = []string{
		"PATH=" + local.TrustedSystemPATH,
		"HOME=" + os.Getenv("HOME"),
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
	}
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func acceptCmd(args []string, out, errOut io.Writer) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		_, _ = fmt.Fprintln(out, acceptUsageText)
		return 0
	}
	fs := flag.NewFlagSet("artel accept", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	root := fs.String("root", "", "local git checkout directory")
	endpoint := fs.String("endpoint", strings.TrimSpace(os.Getenv("ARTEL_ENDPOINT")), "local daemon URL")
	tokenFile := fs.String("token-file", strings.TrimSpace(os.Getenv("ARTEL_TOKEN_FILE")), "owner token file")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 {
		_, _ = fmt.Fprintln(errOut, "artel accept: ожидается номер задачи #N или UUID (используйте artel accept --help)")
		return 2
	}
	if *endpoint != "" && local.Endpoint(*endpoint) != nil {
		_, _ = fmt.Fprintln(errOut, "artel accept: некорректный --endpoint")
		return 2
	}

	ctx := context.Background()
	client, state, err := probeDaemon(ctx, *endpoint, *tokenFile)
	if state != daemonReady {
		_, _ = fmt.Fprintf(errOut, "artel accept: %v\n", err)
		return 1
	}
	defer client.close()

	ref, err := client.resolveRequestRef(ctx, fs.Arg(0))
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel accept: %v\n", err)
		return 1
	}
	var req domain.Request
	if err := client.getJSON(ctx, "/acp/v1/requests/"+ref.RequestID, &req); err != nil {
		_, _ = fmt.Fprintf(errOut, "artel accept: %v\n", err)
		return 1
	}
	if req.State != "done" || req.Result == nil || !isHexRevision(req.Result.Revision) {
		_, _ = fmt.Fprintf(errOut, "artel accept: задача %s не завершена с проверенной ревизией (state=%s)\n", formatRefLabel(ref), req.State)
		return 1
	}
	var chain domain.RequestChain
	_ = client.getJSON(ctx, "/acp/v1/requests/"+ref.RequestID+"/chain", &chain)

	workDir := *root
	if workDir == "" {
		var wdErr error
		workDir, wdErr = os.Getwd()
		if wdErr != nil {
			_, _ = fmt.Fprintln(errOut, "artel accept: не удалось определить текущий каталог")
			return 1
		}
	}
	return inspectCheckoutAndPrintAcceptCommand(ctx, client, workDir, ref, req, chain, out, errOut)
}

func formatRefLabel(ref domain.RequestNumberLookup) string {
	if ref.ShortID > 0 {
		return fmt.Sprintf("#%d", ref.ShortID)
	}
	return ref.RequestID
}

func inspectCheckoutAndPrintAcceptCommand(
	ctx context.Context,
	client *artelClient,
	workDir string,
	ref domain.RequestNumberLookup,
	req domain.Request,
	chain domain.RequestChain,
	out, errOut io.Writer,
) int {
	localGit, err := inspectLocalGitRepo(ctx, workDir)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel accept: %v\n", err)
		return 1
	}
	projects, err := client.listProjects(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel accept: не удалось проверить репозиторий проекта: %v\n", err)
		return 1
	}
	var projRoot string
	for _, p := range projects {
		if p.ID == req.ProjectID {
			projRoot = p.RootPath
			break
		}
	}
	if projRoot == "" {
		_, _ = fmt.Fprintln(errOut, "artel accept: проект задачи не найден в списке проектов arteld")
		return 1
	}
	projGit, err := inspectLocalGitRepo(ctx, projRoot)
	if err != nil || projGit.commonDir != localGit.commonDir {
		_, _ = fmt.Fprintf(errOut, "artel accept: текущий каталог (%s) относится к другому Git-репозиторию (проект задачи: %s)\n", localGit.root, projRoot)
		return 1
	}

	statusOut, err := runReadOnlyGitNoLock(ctx, localGit.root, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel accept: не удалось проверить чистоту рабочего дерева: %v\n", err)
		return 1
	}
	if strings.TrimSpace(statusOut) != "" {
		_, _ = fmt.Fprintln(errOut, "artel accept: рабочее дерево содержит незакоммиченные изменения; очистите или закоммитьте их перед слиянием")
		return 1
	}

	rev := req.Result.Revision
	objType, err := runReadOnlyGitNoLock(ctx, localGit.root, "cat-file", "-t", rev)
	if err != nil || strings.TrimSpace(objType) != "commit" {
		_, _ = fmt.Fprintf(errOut, "artel accept: коммит результата %s недоступен в локальном Git-хранилище\n", rev)
		return 1
	}

	label := formatRefLabel(ref)
	// Check if result revision is already contained in current HEAD (#632).
	if _, err := runReadOnlyGitNoLock(ctx, localGit.root, "merge-base", "--is-ancestor", rev, "HEAD"); err == nil {
		_, _ = fmt.Fprintf(out, "Задача %s (%s) уже содержится в текущем HEAD (%s) — повторное слияние не требуется.\n", label, shortSHA(rev), shortSHA(localGit.head))
		return 0
	}

	baseRev := ""
	if req.Workspace != nil {
		baseRev = req.Workspace.BaseRevision
	}
	_, _ = fmt.Fprintf(out, "Задача %s готова к локальному принятию (изменения ещё не влиты и не опубликованы).\n", label)
	if baseRev != "" {
		_, _ = fmt.Fprintf(out, "Диапазон задачи: %s..%s\n", baseRev, rev)
	}
	if len(chain.Nodes) > 1 {
		rootBase := chain.Nodes[0].BaseRevision
		_, _ = fmt.Fprintf(out, "Внимание (follow-up цепочка из %d задач): слияние %s принесёт также коммиты предков (%s..%s).\n", len(chain.Nodes), shortSHA(rev), rootBase, rev)
	}

	// Only suggest --ff-only when HEAD is a direct ancestor of rev; on divergence suggest --no-ff (#632).
	if _, err := runReadOnlyGitNoLock(ctx, localGit.root, "merge-base", "--is-ancestor", "HEAD", rev); err == nil {
		_, _ = fmt.Fprintln(out, "Команда слияния (fast-forward):")
		_, _ = fmt.Fprintf(out, "  git merge --ff-only %s\n", rev)
	} else {
		_, _ = fmt.Fprintln(out, "Текущий HEAD разошёлся с базой задачи (fast-forward невозможен). Команда слияния:")
		_, _ = fmt.Fprintf(out, "  git merge --no-ff %s\n", rev)
	}
	return 0
}
