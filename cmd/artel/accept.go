package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/tui"
)

const acceptUsageText = `Использование: artel accept N [--root PATH] [--endpoint URL] [--token-file PATH]

Строго read-only команда: проверяет локальный Git-репозиторий (совпадение репо,
чистоту рабочего дерева, наличие объектов ревизии, соотношение с HEAD) и печатает
точную Git-команду слияния по полному неизменяемому SHA.
В task_result_v1 принимает отдельную карточку #N (локальный Git-результат или
артефакт без слияния Git; для многозадачного запроса подсказывает команды по задачам).
В review_flow_v1 принятие выполняется на уровне запроса #N (номер карточки отклоняется).
Никогда не изменяет checkout, не пишет .git/index и не делает git push.`

func runReadOnlyGitNoLock(ctx context.Context, dir string, gitArgs ...string) (string, int, error) {
	gCtx, cancel := context.WithTimeout(ctx, artelGitTimeout)
	defer cancel()
	gitPath, err := local.ResolveTrustedGitBinary()
	if err != nil {
		return "", -1, err
	}
	args := append([]string{"-C", dir, "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}, gitArgs...)
	// #nosec G204 -- gitPath comes from local.ResolveTrustedGitBinary() with hardened read-only flags.
	cmd := exec.CommandContext(gCtx, gitPath, args...)
	cmd.Env = []string{
		"PATH=" + local.TrustedSystemPATH,
		"HOME=" + os.DevNull,
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_NO_LAZY_FETCH=1",
	}
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return string(out), exitErr.ExitCode(), err
		}
		return "", -1, err
	}
	return string(out), 0, nil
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
	reordered := reorderFlags(args,
		map[string]bool{},
		map[string]bool{"root": true, "endpoint": true, "token-file": true},
	)
	if err := fs.Parse(reordered); err != nil || fs.NArg() != 1 {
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
	return dispatchAcceptRef(ctx, client, ref, *root, *endpoint, *tokenFile, out, errOut)
}

func dispatchAcceptRef(
	ctx context.Context,
	client *artelClient,
	ref domain.RequestNumberLookup,
	root, endpoint, tokenFile string,
	out, errOut io.Writer,
) int {
	var req domain.Request
	if err := client.getJSON(ctx, "/acp/v1/requests/"+ref.RequestID, &req); err != nil {
		_, _ = fmt.Fprintf(errOut, "artel accept: %v\n", err)
		return 1
	}
	if isCardRef(ref) {
		if !req.UsesTaskResult() {
			return printAcceptRejectedForCard(errOut, ref, root, endpoint, tokenFile)
		}
		return acceptTaskResultCard(ctx, client, root, ref, req, out, errOut)
	}
	if req.UsesTaskResult() && req.State == "done" && (req.Result == nil || !isHexRevision(req.Result.Revision)) {
		return printAcceptMultiTaskRequestHint(ctx, client, ref, req, root, endpoint, tokenFile, errOut)
	}
	if req.State != "done" || req.Result == nil || !isHexRevision(req.Result.Revision) {
		_, _ = fmt.Fprintf(errOut, "artel accept: задача %s не завершена с проверенной ревизией (state=%s)\n", formatRefLabel(ref), req.State)
		return 1
	}
	var chain domain.RequestChain
	chainErr := client.getJSON(ctx, "/acp/v1/requests/"+ref.RequestID+"/chain", &chain)

	workDir := root
	if workDir == "" {
		var wdErr error
		workDir, wdErr = os.Getwd()
		if wdErr != nil {
			_, _ = fmt.Fprintln(errOut, "artel accept: не удалось определить текущий каталог")
			return 1
		}
	}
	return inspectCheckoutAndPrintAcceptCommand(ctx, client, workDir, ref, req, chain, chainErr, out, errOut)
}

func printAcceptRejectedForCard(errOut io.Writer, ref domain.RequestNumberLookup, root, endpoint, tokenFile string) int {
	var flags []string
	if root != "" {
		flags = append(flags, "--root", shellQuote(root))
	}
	flags = appendConnectionRecoveryFlags(flags, endpoint, tokenFile)
	prefix := "artel accept"
	if len(flags) > 0 {
		prefix += " " + strings.Join(flags, " ")
	}
	_, _ = fmt.Fprintf(errOut, "artel accept: #%d — карточка запроса %s; принятие сливает весь запрос целиком. Выполните:\n  %s -- %s\n",
		ref.ShortID, formatParentRequestLabel(ref), prefix, shellQuote(parentRequestCLIArg(ref)))
	return 1
}

func acceptTaskResultCard(
	ctx context.Context,
	client *artelClient,
	root string,
	ref domain.RequestNumberLookup,
	req domain.Request,
	out, errOut io.Writer,
) int {
	var card domain.RequestCard
	if err := client.getJSON(ctx, "/acp/v1/requests/"+ref.RequestID+"/cards/"+ref.CardID, &card); err != nil {
		_, _ = fmt.Fprintf(errOut, "artel accept: %v\n", err)
		return 1
	}
	if card.ResultState == nil || card.ResultState.AcceptanceState != domain.CardAcceptanceStateAccepted || card.ResultState.AcceptedResultVersion < 1 {
		_, _ = fmt.Fprintf(errOut, "artel accept: задача %s ещё не принята (state=%s)\n", formatRefLabel(ref), card.State)
		return 1
	}
	var resPage struct {
		Items []domain.CardResult `json:"items"`
	}
	if err := client.getJSON(ctx, fmt.Sprintf("/acp/v1/requests/%s/cards/%s/results?version=%d", ref.RequestID, ref.CardID, card.ResultState.AcceptedResultVersion), &resPage); err != nil {
		_, _ = fmt.Fprintf(errOut, "artel accept: %v\n", err)
		return 1
	}
	var accepted *domain.CardResult
	for i := range resPage.Items {
		if resPage.Items[i].ResultVersion == card.ResultState.AcceptedResultVersion {
			accepted = &resPage.Items[i]
			break
		}
	}
	if accepted == nil {
		_, _ = fmt.Fprintf(errOut, "artel accept: принятая версия результата v%d для задачи %s не найдена\n", card.ResultState.AcceptedResultVersion, formatRefLabel(ref))
		return 1
	}
	if accepted.DeliverableKind == domain.DeliverableKindArtifact {
		_, _ = fmt.Fprintf(out, "Задача %s принята как артефакт (v%d, id=%s, sha256=%s) — слияние Git не требуется.\n",
			formatRefLabel(ref), accepted.ResultVersion, accepted.ArtifactID, accepted.ArtifactDigest)
		return 0
	}
	if !isHexRevision(accepted.HeadRevision) {
		_, _ = fmt.Fprintf(errOut, "artel accept: задача %s не имеет проверенной Git-ревизии\n", formatRefLabel(ref))
		return 1
	}
	workDir := root
	if workDir == "" {
		var wdErr error
		workDir, wdErr = os.Getwd()
		if wdErr != nil {
			_, _ = fmt.Fprintln(errOut, "artel accept: не удалось определить текущий каталог")
			return 1
		}
	}
	synthReq := req
	synthReq.Result = &domain.RequestResult{Revision: accepted.HeadRevision}
	synthReq.Workspace = &domain.RequestWorkspace{BaseRevision: accepted.BaseRevision, Branch: accepted.Branch}
	code := inspectCheckoutAndPrintAcceptCommand(ctx, client, workDir, ref, synthReq, domain.RequestChain{}, nil, out, errOut)
	if code == 0 && card.ResultState.DeliveryTarget == domain.DeliveryTargetMR && card.ResultState.PublicationState != domain.CardPublicationStatePublished {
		_, _ = fmt.Fprintf(out, "Статус публикации MR: %s (результат принят локально, MR ещё не опубликован).\n", card.ResultState.PublicationState)
	}
	return code
}

func printAcceptMultiTaskRequestHint(
	ctx context.Context,
	client *artelClient,
	ref domain.RequestNumberLookup,
	req domain.Request,
	root, endpoint, tokenFile string,
	errOut io.Writer,
) int {
	var cardsPage struct {
		Items []domain.RequestCard `json:"items"`
	}
	_ = client.getJSON(ctx, "/acp/v1/requests/"+req.ID+"/cards?limit=50", &cardsPage)
	var flags []string
	if root != "" {
		flags = append(flags, "--root", shellQuote(root))
	}
	flags = appendConnectionRecoveryFlags(flags, endpoint, tokenFile)
	prefix := "artel accept"
	if len(flags) > 0 {
		prefix += " " + strings.Join(flags, " ")
	}
	_, _ = fmt.Fprintf(errOut, "artel accept: запрос %s состоит из нескольких независимых задач; примите нужные задачи отдельно:\n", formatRefLabel(ref))
	for _, c := range cardsPage.Items {
		if c.ShortID > 0 {
			_, _ = fmt.Fprintf(errOut, "  %s -- %d   # %s\n", prefix, c.ShortID, tui.SanitizeInline(c.Title))
		}
	}
	return 1
}

func formatRefLabel(ref domain.RequestNumberLookup) string {
	if isCardRef(ref) && ref.ShortID > 0 {
		if ref.RequestShortID > 0 {
			return fmt.Sprintf("#%d (запрос #%d)", ref.ShortID, ref.RequestShortID)
		}
		return fmt.Sprintf("#%d", ref.ShortID)
	}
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
	chainErr error,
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

	if rc := checkAcceptReadOnlyFiltersAndCleanTree(ctx, localGit.root, errOut); rc != 0 {
		return rc
	}

	rev := req.Result.Revision
	objType, _, err := runReadOnlyGitNoLock(ctx, localGit.root, "cat-file", "-t", rev)
	if err != nil || strings.TrimSpace(objType) != "commit" {
		_, _ = fmt.Fprintf(errOut, "artel accept: коммит результата %s недоступен в локальном Git-хранилище\n", rev)
		return 1
	}

	label := formatRefLabel(ref)
	isFF, ancCode := verifyAcceptRevisionAncestry(ctx, localGit, label, rev, out, errOut)
	if ancCode != 0 {
		if ancCode < 0 {
			return 0
		}
		return ancCode
	}

	baseRev := ""
	if req.Workspace != nil {
		baseRev = req.Workspace.BaseRevision
	}
	_, _ = fmt.Fprintf(out, "Задача %s готова к локальному принятию (изменения ещё не влиты и не опубликованы).\n", label)
	if baseRev != "" {
		_, _ = fmt.Fprintf(out, "Диапазон задачи: %s..%s\n", baseRev, rev)
	}
	printAcceptFollowUpWarning(out, req, chain, chainErr, rev)

	quotedRoot := shellQuote(localGit.root)
	if isFF {
		_, _ = fmt.Fprintln(out, "Команда слияния (fast-forward):")
		_, _ = fmt.Fprintf(out, "  git -C %s merge --ff-only %s\n", quotedRoot, rev)
	} else {
		_, _ = fmt.Fprintln(out, "Текущий HEAD разошёлся с базой задачи (fast-forward невозможен). Команда слияния:")
		_, _ = fmt.Fprintf(out, "  git -C %s merge --no-ff %s\n", quotedRoot, rev)
	}
	return 0
}

func checkAcceptReadOnlyFiltersAndCleanTree(ctx context.Context, repoRoot string, errOut io.Writer) int {
	cfgOut, _, cfgErr := runReadOnlyGitNoLock(ctx, repoRoot, "config", "--list", "-z")
	if cfgErr != nil {
		_, _ = fmt.Fprintf(errOut, "artel accept: не удалось проверить эффективную конфигурацию Git: %v\n", cfgErr)
		return 1
	}
	if hasActiveGitContentFilter(cfgOut) {
		_, _ = fmt.Fprintln(errOut, "artel accept: в эффективной конфигурации Git заданы внешние фильтры (filter.*.clean/process/smudge) — read-only проверка git status заблокирована")
		return 1
	}
	statusOut, _, err := runReadOnlyGitNoLock(ctx, repoRoot, "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=dirty")
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel accept: не удалось проверить чистоту рабочего дерева: %v\n", err)
		return 1
	}
	if strings.TrimSpace(statusOut) != "" {
		_, _ = fmt.Fprintln(errOut, "artel accept: рабочее дерево содержит незакоммиченные изменения; очистите или закоммитьте их перед слиянием")
		return 1
	}
	return 0
}

func hasActiveGitContentFilter(nulList string) bool {
	effective := make(map[string]string)
	for _, entry := range strings.Split(nulList, "\x00") {
		if entry == "" {
			continue
		}
		key, val, ok := strings.Cut(entry, "\n")
		if !ok {
			key, val, ok = strings.Cut(entry, "=")
		}
		if !ok {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(key))
		if strings.HasPrefix(k, "filter.") && (strings.HasSuffix(k, ".clean") || strings.HasSuffix(k, ".process") || strings.HasSuffix(k, ".smudge")) {
			effective[k] = strings.TrimSpace(val)
		}
	}
	for _, v := range effective {
		if v != "" {
			return true
		}
	}
	return false
}

// verifyAcceptRevisionAncestry returns (isFF, code) where code=-1 means already contained (exit 0).
func verifyAcceptRevisionAncestry(ctx context.Context, localGit localGitInfo, label, rev string, out, errOut io.Writer) (bool, int) {
	_, rcRevAnc, revAncErr := runReadOnlyGitNoLock(ctx, localGit.root, "merge-base", "--is-ancestor", rev, "HEAD")
	if revAncErr == nil {
		_, _ = fmt.Fprintf(out, "Задача %s (%s) уже содержится в текущем HEAD (%s) — повторное слияние не требуется.\n", label, shortSHA(rev), shortSHA(localGit.head))
		return false, -1
	}
	if rcRevAnc != 1 {
		_, _ = fmt.Fprintf(errOut, "artel accept: не удалось проверить отношение %s к HEAD (%v)\n", shortSHA(rev), revAncErr)
		return false, 1
	}
	_, rcHeadAnc, headAncErr := runReadOnlyGitNoLock(ctx, localGit.root, "merge-base", "--is-ancestor", "HEAD", rev)
	if headAncErr == nil {
		return true, 0
	}
	if rcHeadAnc != 1 {
		_, _ = fmt.Fprintf(errOut, "artel accept: не удалось проверить историю между HEAD и %s (%v)\n", shortSHA(rev), headAncErr)
		return false, 1
	}
	mbOut, _, mbErr := runReadOnlyGitNoLock(ctx, localGit.root, "merge-base", "HEAD", rev)
	if mbErr != nil || strings.TrimSpace(mbOut) == "" {
		_, _ = fmt.Fprintf(errOut, "artel accept: HEAD и %s не имеют общего предка (unrelated histories) — автоматическая рекомендация слияния невозможна\n", shortSHA(rev))
		return false, 1
	}
	return false, 0
}

func printAcceptFollowUpWarning(out io.Writer, req domain.Request, chain domain.RequestChain, chainErr error, rev string) {
	isChild := req.Continuation != nil && req.Continuation.ParentRequestID != ""
	if !isChild {
		if chainErr != nil {
			_, _ = fmt.Fprintf(out, "Примечание: не удалось проверить принадлежность к follow-up-цепочке (%v).\n", chainErr)
		}
		return
	}
	ancCount := countChainAncestors(req.ID, chain)
	if ancCount == 0 && req.Continuation.ChainDepth > 0 {
		ancCount = req.Continuation.ChainDepth
	}
	rootBase := ""
	if len(chain.Nodes) > 0 && chain.RootRequestID != "" {
		for _, n := range chain.Nodes {
			if n.RequestID == chain.RootRequestID {
				rootBase = n.BaseRevision
				break
			}
		}
	}
	if rootBase != "" {
		_, _ = fmt.Fprintf(out, "Внимание (follow-up, предков в цепочке: %d): слияние %s принесёт также коммиты предков (%s..%s).\n", ancCount, shortSHA(rev), rootBase, rev)
	} else {
		_, _ = fmt.Fprintf(out, "Внимание (follow-up, предков в цепочке: %d): слияние %s принесёт также коммиты предков.\n", ancCount, shortSHA(rev))
	}
}

func countChainAncestors(reqID string, chain domain.RequestChain) int {
	byID := make(map[string]domain.RequestChainNode, len(chain.Nodes))
	for _, n := range chain.Nodes {
		byID[n.RequestID] = n
	}
	count := 0
	seen := map[string]bool{reqID: true}
	cur := reqID
	for range len(chain.Nodes) {
		node, ok := byID[cur]
		if !ok || node.ParentRequestID == "" || seen[node.ParentRequestID] {
			break
		}
		seen[node.ParentRequestID] = true
		count++
		cur = node.ParentRequestID
	}
	return count
}
