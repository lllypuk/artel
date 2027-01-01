package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const runUsageText = `Использование: artel run [флаги] "Текст задачи"

Ставит задачу на выполнение в текущем Git-репозитории через локальный arteld.
По умолчанию используется режим direct (без координатора).

Флаги:
  --team                 Использовать режим coordinator (требует профиль координатора в проекте)
  --review-policy POLICY Политика ревью (strict по умолчанию | mvp только с --team / task_result_v1)
  --root PATH            Каталог Git-репозитория (по умолчанию текущий каталог)
  --endpoint URL         Адрес локального arteld
  --token-file PATH      Файл токена владельца
  --data-dir PATH        Каталог данных arteld (для локального запуска, если демон остановлен)
  --acp-config PATH      Путь к acp.json (для локального запуска, если демон остановлен)
  --listen ADDR          Адрес для локального запуска arteld (по умолчанию 127.0.0.1:7331)
  --arteld PATH          Явный доверенный абсолютный путь к бинарнику arteld
  --developer NAME       Профиль разработчика при первой привязке проекта
  --coordinator NAME     Профиль координатора при первой привязке с --team
  --review-mode MODE     Режим ревью при первой привязке (revmux|coordinator; по умолчанию revmux при наличии профиля)
  --review NAME          Профиль revmux при первой привязке проекта
  --delivery-checks NAME Профиль проверок кандидата (delivery_checks) при первой привязке проекта
  --request-id UUID      Явный Idempotency-Key для повторного запроса при потере ответа
  --expected-head SHA    Явный HEAD коммит для повторного запроса (не пересчитывать HEAD)
  --non-interactive      Запретить интерактивные запросы [Y/n] (отказ вместо ожидания ввода)
  --help, -h             Показать эту справку`

type runTaskOptions struct {
	team                   bool
	reviewPolicy           string
	hasReviewPolicy        bool
	root                   string
	endpoint               string
	tokenFile              string
	dataDir                string
	acpConfig              string
	listen                 string
	listenExplicit         bool
	arteldBin              string
	developer              string
	coordinator            string
	reviewMode             string
	hasReviewMode          bool
	review                 string
	deliveryChecks         string
	requestID              string
	projectID              string
	expectedHead           string
	expectedProjectVersion int64
	expectedBindingVersion int64
	nonInteractive         bool
	goal                   string
}

var startLocalDaemonFn = startDetachedArteld

func parseRunTaskArgs(args []string, out io.Writer) (runTaskOptions, bool, int, string) {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		_, _ = fmt.Fprintln(out, runUsageText)
		return runTaskOptions{}, true, 0, ""
	}
	opts := runTaskOptions{
		endpoint: strings.TrimSpace(os.Getenv("ARTEL_ENDPOINT")),
		listen:   "127.0.0.1:7331",
	}
	if envTok := strings.TrimSpace(os.Getenv("ARTEL_TOKEN_FILE")); envTok != "" {
		opts.tokenFile = envTok
	}
	fs := flag.NewFlagSet("artel run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&opts.team, "team", false, "coordinator mode")
	fs.StringVar(&opts.reviewPolicy, "review-policy", "", "explicit review policy (strict|mvp; mvp requires --team)")
	fs.StringVar(&opts.root, "root", "", "git repository directory")
	fs.StringVar(&opts.endpoint, "endpoint", opts.endpoint, "local daemon URL")
	fs.StringVar(&opts.tokenFile, "token-file", opts.tokenFile, "owner token file")
	fs.StringVar(&opts.dataDir, "data-dir", "", "arteld data directory")
	fs.StringVar(&opts.acpConfig, "acp-config", "", "arteld ACP config path")
	fs.StringVar(&opts.listen, "listen", opts.listen, "arteld listen address")
	fs.StringVar(&opts.arteldBin, "arteld", "", "trusted absolute path to arteld")
	fs.StringVar(&opts.developer, "developer", "", "developer profile for first-time attach")
	fs.StringVar(&opts.coordinator, "coordinator", "", "coordinator profile for first-time attach")
	fs.StringVar(&opts.reviewMode, "review-mode", "", "review mode for first-time attach (revmux|coordinator)")
	fs.StringVar(&opts.review, "review", "", "review profile for first-time attach")
	fs.StringVar(&opts.deliveryChecks, "delivery-checks", "", "delivery checks profile for first-time attach")
	fs.StringVar(&opts.requestID, "request-id", "", "explicit idempotency UUID for create recovery")
	fs.StringVar(&opts.projectID, "project-id", "", "explicit project UUID for create recovery")
	fs.StringVar(&opts.expectedHead, "expected-head", "", "explicit expected HEAD SHA")
	fs.Int64Var(&opts.expectedProjectVersion, "expected-project-version", 0, "optional expected project version for create policy pinning")
	fs.Int64Var(&opts.expectedBindingVersion, "expected-binding-version", 0, "optional expected durable binding version for create policy pinning")
	fs.BoolVar(&opts.nonInteractive, "non-interactive", false, "disable interactive confirmations")
	reordered := reorderFlags(args,
		map[string]bool{"team": true, "non-interactive": true},
		map[string]bool{
			"review-policy": true,
			"root":          true, "endpoint": true, "token-file": true, "data-dir": true,
			"acp-config": true, "arteld": true, "listen": true,
			"developer": true, "coordinator": true, "review-mode": true, "review": true,
			"delivery-checks": true,
			"request-id":      true, "project-id": true, "expected-head": true,
			"expected-project-version": true, "expected-binding-version": true,
		},
	)
	if err := fs.Parse(reordered); err != nil {
		return runTaskOptions{}, false, 2, "некорректные аргументы (используйте artel run --help)"
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "listen":
			opts.listenExplicit = true
		case "review-mode":
			opts.hasReviewMode = true
		case "review-policy":
			opts.hasReviewPolicy = true
		}
	})
	if fs.NArg() != 1 || strings.TrimSpace(fs.Arg(0)) == "" {
		return runTaskOptions{}, false, 2, `ожидается одна непустая цель: artel run "Текст задачи"`
	}
	opts.goal = strings.TrimSpace(fs.Arg(0))
	if msg := validateRunTaskOptions(&opts); msg != "" {
		return runTaskOptions{}, false, 2, msg
	}
	return opts, false, 0, ""
}

func validateRunTaskOptions(opts *runTaskOptions) string {
	if opts.endpoint != "" {
		if local.Endpoint(opts.endpoint) != nil {
			return "некорректный --endpoint"
		}
		if u, uErr := url.Parse(opts.endpoint); uErr == nil && u.Host != "" {
			if !opts.listenExplicit {
				opts.listen = u.Host
			} else if opts.listen != u.Host {
				return fmt.Sprintf("--listen (%s) не совпадает с адресом --endpoint (%s)", opts.listen, u.Host)
			}
		}
	}
	if opts.requestID != "" {
		if parsed, err := uuid.Parse(opts.requestID); err != nil || parsed.String() != opts.requestID {
			return "--request-id должен быть каноническим UUID"
		}
	}
	if opts.projectID != "" {
		if parsed, err := uuid.Parse(opts.projectID); err != nil || parsed.String() != opts.projectID {
			return "--project-id должен быть каноническим UUID"
		}
	}
	if opts.expectedHead != "" && !isHexRevision(opts.expectedHead) {
		return "--expected-head должен быть полным SHA коммита"
	}
	return validateRunPolicyOptions(opts)
}

func validateRunPolicyOptions(opts *runTaskOptions) string {
	if opts.hasReviewMode && !domain.ValidReviewMode(domain.ReviewMode(opts.reviewMode)) {
		return "--review-mode должен быть revmux или coordinator"
	}
	if opts.hasReviewPolicy {
		if opts.reviewPolicy != domain.RequestReviewPolicyStrict && opts.reviewPolicy != domain.RequestReviewPolicyMVP {
			return "--review-policy должен быть strict или mvp"
		}
		if opts.reviewPolicy == domain.RequestReviewPolicyMVP && !opts.team {
			return "--review-policy mvp требует --team (протокол task_result_v1)"
		}
	}
	if opts.expectedProjectVersion < 0 {
		return "--expected-project-version должен быть положительным целым"
	}
	if opts.expectedBindingVersion < 0 {
		return "--expected-binding-version должен быть положительным целым"
	}
	return ""
}

func promptConfirm(reader *bufio.Reader, out io.Writer, question string, defaultYes, nonInteractive bool) bool {
	if nonInteractive || reader == nil {
		return false
	}
	suffix := " [y/N]: "
	if defaultYes {
		suffix = " [Y/n]: "
	}
	_, _ = fmt.Fprint(out, question+suffix)
	line, err := reader.ReadString('\n')
	if err != nil && len(strings.TrimSpace(line)) == 0 {
		return false
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans == "" {
		return defaultYes
	}
	return ans == "y" || ans == "yes" || ans == "д" || ans == "да"
}

func resolveTrustedArteldBinary(explicitPath, repoRoot string) (string, error) {
	candidate := strings.TrimSpace(explicitPath)
	if candidate == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", errors.New("не удалось определить путь к бинарнику artel")
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		candidate = filepath.Join(filepath.Dir(exe), "arteld")
	}
	if !filepath.IsAbs(candidate) {
		return "", errors.New("путь к arteld должен быть абсолютным")
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", fmt.Errorf("бинарник arteld недоступен: %s", candidate)
	}
	info, err := os.Stat(resolved)
	if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("arteld не является исполняемым файлом: %s", resolved)
	}
	if repoRoot != "" {
		cleanRepo := canonicalPath(repoRoot)
		cleanBin := filepath.Clean(resolved)
		if cleanBin == cleanRepo || strings.HasPrefix(cleanBin, cleanRepo+string(filepath.Separator)) {
			return "", errors.New("отказ запускать arteld, расположенный внутри рабочего Git-репозитория")
		}
	}
	return filepath.Clean(resolved), nil
}

func resolveDefaultACPConfigPath(explicit, tokenFile string) string {
	if strings.TrimSpace(explicit) != "" {
		return strings.TrimSpace(explicit)
	}
	if dir := filepath.Dir(strings.TrimSpace(tokenFile)); dir != "" && dir != "." {
		return filepath.Join(dir, "acp.json")
	}
	return ""
}

func buildTrustedStartCommand(arteldPath string, paths local.Paths, listen, acpConfigPath string) []string {
	cmd := []string{
		"/usr/bin/env",
		"PATH=" + local.TrustedSystemPATH,
		arteldPath,
		"--data-dir", paths.DataDir,
		"--token-file", paths.TokenFile,
		"--listen", listen,
	}
	if acpConfigPath != "" {
		cmd = append(cmd, "--acp-config", acpConfigPath)
	}
	return cmd
}

func startDetachedArteld(cmdArgs []string, dataDir string) error {
	if len(cmdArgs) < 3 {
		return errors.New("некорректная команда запуска arteld")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	logPath := filepath.Join(dataDir, "arteld.log")
	// #nosec G304 -- logPath is strictly inside the owner's private dataDir.
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = logFile.Close() }()
	// #nosec G204 -- cmdArgs begins with /usr/bin/env and a verified absolute arteld path outside repo.
	cmd := exec.CommandContext(context.Background(), cmdArgs[0], cmdArgs[1:]...)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func ensureDaemonReady(ctx context.Context, opts runTaskOptions, repoRoot string, reader *bufio.Reader, out, errOut io.Writer) (*artelClient, int) {
	client, state, err := probeDaemon(ctx, opts.endpoint, opts.tokenFile)
	if state == daemonReady {
		return client, 0
	}
	if state == daemonAuthError || state == daemonUnavailable {
		_, _ = fmt.Fprintf(errOut, "artel run: %v\n", err)
		return nil, 1
	}
	// Confirmed stopped: show trusted command and offer explicit local start [Y/n].
	paths, pErr := local.Resolve(opts.dataDir, opts.tokenFile)
	if pErr != nil {
		_, _ = fmt.Fprintln(errOut, "artel run: не удалось определить локальные пути artel")
		return nil, 1
	}
	arteldPath, bErr := resolveTrustedArteldBinary(opts.arteldBin, repoRoot)
	if bErr != nil {
		_, _ = fmt.Fprintf(errOut, "artel run: arteld не запущен; %v\n", bErr)
		return nil, 1
	}
	acpCfg := resolveDefaultACPConfigPath(opts.acpConfig, paths.TokenFile)
	if acpCfg == "" {
		_, _ = fmt.Fprintln(errOut, "artel run: локальный arteld не запущен и путь к ACP-конфигурации не определён. Выполните настройку: artelctl init --apply")
		return nil, 1
	}
	if _, statErr := os.Stat(acpCfg); statErr != nil {
		if opts.acpConfig != "" {
			_, _ = fmt.Fprintf(errOut, "artel run: файл --acp-config не найден: %s\n", acpCfg)
			return nil, 1
		}
		_, _ = fmt.Fprintf(errOut, "artel run: локальный arteld не запущен и ACP-конфигурация (%s) ещё не создана.\n", acpCfg)
		_, _ = fmt.Fprintf(errOut, "Выполните первичную настройку до запуска arteld:\n  artelctl init --apply --token-file %s --data-dir %s\n",
			shellQuote(paths.TokenFile), shellQuote(paths.DataDir))
		return nil, 1
	}
	startCmd := buildTrustedStartCommand(arteldPath, paths, opts.listen, acpCfg)
	_, _ = fmt.Fprintln(out, "Локальный arteld не запущен. Команда запуска:")
	_, _ = fmt.Fprintln(out, "  "+shellQuoteArgs(startCmd))
	if !promptConfirm(reader, out, "Запустить arteld локально сейчас?", true, opts.nonInteractive) {
		_, _ = fmt.Fprintln(errOut, "artel run: запуск arteld отменён; запустите команду выше вручную и повторите artel run")
		return nil, 1
	}
	if err := startLocalDaemonFn(startCmd, paths.DataDir); err != nil {
		_, _ = fmt.Fprintf(errOut, "artel run: не удалось запустить arteld: %v\n", err)
		return nil, 1
	}
	deadline := time.Now().Add(daemonStartTimeout)
	for time.Now().Before(deadline) {
		c, st, pErr := probeDaemon(ctx, opts.endpoint, opts.tokenFile)
		if st == daemonReady {
			return c, 0
		}
		if st == daemonAuthError {
			_, _ = fmt.Fprintf(errOut, "artel run: %v\n", pErr)
			return nil, 1
		}
		time.Sleep(150 * time.Millisecond)
	}
	_, _ = fmt.Fprintln(errOut, "artel run: arteld не вышел на связь за 10 с; проверьте лог в data-dir")
	return nil, 1
}

func selectCatalogProfile(profiles []acp.SafeRoleProfileSummary, explicit string, roleLabel string) (app.AttachProfileSelection, error) {
	if explicit != "" {
		for _, p := range profiles {
			if p.Name == explicit {
				return app.AttachProfileSelection{Name: p.Name, Version: p.Version}, nil
			}
		}
		return app.AttachProfileSelection{}, fmt.Errorf("профиль %s %q не найден в каталоге arteld", roleLabel, explicit)
	}
	if len(profiles) == 1 {
		return app.AttachProfileSelection{Name: profiles[0].Name, Version: profiles[0].Version}, nil
	}
	if len(profiles) == 0 {
		return app.AttachProfileSelection{}, fmt.Errorf("в arteld нет загруженных профилей для %s (выполните artelctl init --apply)", roleLabel)
	}
	names := make([]string, len(profiles))
	for i, p := range profiles {
		names[i] = p.Name
	}
	return app.AttachProfileSelection{}, fmt.Errorf("найдено несколько профилей (%s): укажите --%s явно", strings.Join(names, ", "), roleLabel)
}

func resolveAttachReviewPolicy(catalog app.ACPProfileCatalogResponse, opts runTaskOptions, existing *app.ProjectSummary) (domain.ReviewMode, *app.AttachProfileSelection, bool, error) {
	mode := domain.ReviewModeCoordinator
	upgradeMode := false
	switch {
	case opts.hasReviewMode:
		mode = domain.ReviewMode(opts.reviewMode)
		if existing != nil && existing.ReviewMode == domain.ReviewModeRevmux && mode == domain.ReviewModeCoordinator {
			return "", nil, false, errors.New("нельзя ослабить режим ревью существующего проекта с revmux до coordinator")
		}
		if existing != nil && existing.ReviewMode == domain.ReviewModeCoordinator && mode == domain.ReviewModeRevmux {
			upgradeMode = true
		}
	case existing != nil && existing.ReviewMode == domain.ReviewModeRevmux:
		mode = domain.ReviewModeRevmux
	case len(catalog.ReviewProfiles) > 0:
		mode = domain.ReviewModeRevmux
		if existing != nil && existing.ReviewMode == domain.ReviewModeCoordinator {
			upgradeMode = true
		}
	}
	revSel, err := selectCatalogReviewProfile(catalog.ReviewProfiles, opts.review, mode)
	if err != nil {
		return "", nil, false, err
	}
	return mode, revSel, upgradeMode, nil
}

func selectCatalogReviewProfile(profiles []acp.SafeReviewProfileSummary, explicit string, mode domain.ReviewMode) (*app.AttachProfileSelection, error) {
	if explicit != "" {
		for _, rp := range profiles {
			if rp.Name == explicit {
				sel := app.AttachProfileSelection{Name: rp.Name, Version: rp.Version}
				return &sel, nil
			}
		}
		return nil, fmt.Errorf("профиль ревью %q не найден в каталоге arteld", explicit)
	}
	if mode != domain.ReviewModeRevmux {
		return nil, nil
	}
	switch len(profiles) {
	case 0:
		return nil, errors.New("в arteld нет профилей revmux; настройте профиль или укажите --review-mode coordinator")
	case 1:
		sel := app.AttachProfileSelection{Name: profiles[0].Name, Version: profiles[0].Version}
		return &sel, nil
	default:
		names := make([]string, len(profiles))
		for i, rp := range profiles {
			names[i] = rp.Name
		}
		return nil, fmt.Errorf("найдено несколько профилей revmux (%s): укажите --review NAME или --review-mode coordinator", strings.Join(names, ", "))
	}
}

func selectCatalogDeliveryChecksProfile(profiles []acp.SafeDeliveryCheckProfileSummary, explicit string) (*app.AttachProfileSelection, error) {
	if explicit == "" {
		return nil, nil
	}
	for _, cp := range profiles {
		if cp.Name == explicit {
			sel := app.AttachProfileSelection{Name: cp.Name, Version: cp.Version}
			return &sel, nil
		}
	}
	return nil, fmt.Errorf("профиль проверок %q не найден в каталоге arteld", explicit)
}

func printAttachPreviewSummary(out io.Writer, gitInfo localGitInfo, devSel, coordSel app.AttachProfileSelection, mode domain.ReviewMode, revSel, checksSel *app.AttachProfileSelection, opts runTaskOptions, catalog app.ACPProfileCatalogResponse) {
	_, _ = fmt.Fprintf(out, "Репозиторий %s (HEAD %s) ещё не привязан к arteld.\n", gitInfo.root, shortSHA(gitInfo.head))
	_, _ = fmt.Fprintf(out, "Профиль разработчика: %s\n", devSel.Name)
	if coordSel.Name != "" {
		_, _ = fmt.Fprintf(out, "Профиль координатора: %s\n", coordSel.Name)
	}
	switch {
	case mode == domain.ReviewModeRevmux && revSel != nil:
		_, _ = fmt.Fprintf(out, "Режим ревью: revmux (профиль %s, обязательное)\n", revSel.Name)
	case opts.hasReviewMode && mode == domain.ReviewModeCoordinator:
		_, _ = fmt.Fprintln(out, "Режим ревью: coordinator (ВНИМАНИЕ: обязательное ревью revmux отключено флагом --review-mode coordinator)")
	default:
		_, _ = fmt.Fprintln(out, "Режим ревью: coordinator (профиль revmux не настроен в каталоге arteld)")
	}
	switch {
	case checksSel != nil:
		_, _ = fmt.Fprintf(out, "Проверки кандидата: %s\n", checksSel.Name)
	case len(catalog.DeliveryCheckProfiles) > 0:
		names := make([]string, len(catalog.DeliveryCheckProfiles))
		for i, cp := range catalog.DeliveryCheckProfiles {
			names[i] = cp.Name
		}
		_, _ = fmt.Fprintf(out, "Проверки кандидата: не настроены (доступны: %s; укажите --delivery-checks NAME)\n", strings.Join(names, ", "))
	default:
		_, _ = fmt.Fprintln(out, "Проверки кандидата: не настроены")
	}
}

func attachUnboundProject(ctx context.Context, client *artelClient, opts runTaskOptions, gitInfo localGitInfo, existing *app.ProjectSummary, reader *bufio.Reader, out, errOut io.Writer) (app.ProjectSummary, app.ProjectReadinessReport, int) {
	var catalog app.ACPProfileCatalogResponse
	if err := client.getJSON(ctx, "/v1/acp/profiles", &catalog); err != nil {
		_, _ = fmt.Fprintf(errOut, "artel run: не удалось получить каталог профилей arteld: %v\n", err)
		return app.ProjectSummary{}, app.ProjectReadinessReport{}, 1
	}
	devSel, err := selectCatalogProfile(catalog.Profiles, opts.developer, "developer")
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel run: %v\n", err)
		return app.ProjectSummary{}, app.ProjectReadinessReport{}, 1
	}
	var coordSel app.AttachProfileSelection
	if opts.team || opts.coordinator != "" {
		coordSel, err = selectCatalogProfile(catalog.Profiles, opts.coordinator, "coordinator")
		if err != nil {
			_, _ = fmt.Fprintf(errOut, "artel run: %v\n", err)
			return app.ProjectSummary{}, app.ProjectReadinessReport{}, 1
		}
	}
	reviewMode, revSel, upgradeReviewMode, err := resolveAttachReviewPolicy(catalog, opts, existing)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel run: %v\n", err)
		return app.ProjectSummary{}, app.ProjectReadinessReport{}, 1
	}
	checksSel, err := selectCatalogDeliveryChecksProfile(catalog.DeliveryCheckProfiles, opts.deliveryChecks)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel run: %v\n", err)
		return app.ProjectSummary{}, app.ProjectReadinessReport{}, 1
	}
	printAttachPreviewSummary(out, gitInfo, devSel, coordSel, reviewMode, revSel, checksSel, opts, catalog)
	if !promptConfirm(reader, out, "Привязать этот репозиторий к arteld?", true, opts.nonInteractive) {
		_, _ = fmt.Fprintln(errOut, "artel run: привязка проекта отменена")
		return app.ProjectSummary{}, app.ProjectReadinessReport{}, 1
	}
	attachReq := app.AttachProjectRequest{
		RootPath:              gitInfo.root,
		ReviewMode:            &reviewMode,
		UpgradeReviewMode:     upgradeReviewMode,
		ExpectedHead:          gitInfo.head,
		ExpectedRepoCommonDir: gitInfo.commonDir,
		ExpectedObjectFormat:  gitInfo.objectFormat,
		Coordinator:           coordSel,
		Developer:             devSel,
		Review:                revSel,
		DeliveryChecks:        checksSel,
	}
	if existing != nil {
		attachReq.ProjectID = existing.ID
		attachReq.ExpectedProjectVersion = existing.Version
	} else {
		attachReq.Name = filepath.Base(gitInfo.root)
	}
	attachKey := uuid.NewV4().String()
	var attachResp struct {
		Project app.ProjectSummary       `json:"project"`
		Binding domain.ProjectACPBinding `json:"binding"`
	}
	if err := client.postJSON(ctx, "/v1/projects/attach", attachKey, attachReq, &attachResp); err != nil {
		_, _ = fmt.Fprintf(errOut, "artel run: ошибка привязки проекта: %v\n", err)
		printAttachRecoveryHint(errOut, attachKey, attachReq, opts.endpoint, opts.tokenFile)
		return app.ProjectSummary{}, app.ProjectReadinessReport{}, 1
	}
	var readiness app.ProjectReadinessReport
	if err := client.getJSON(ctx, "/v1/projects/"+attachResp.Project.ID+"/readiness", &readiness); err != nil {
		_, _ = fmt.Fprintf(errOut, "artel run: проект привязан, но readiness недоступен: %v\n", err)
		return app.ProjectSummary{}, app.ProjectReadinessReport{}, 1
	}
	if rc := verifyAttachedReadinessConsistency(attachResp.Project, attachResp.Binding, readiness, errOut); rc != 0 {
		return app.ProjectSummary{}, app.ProjectReadinessReport{}, rc
	}
	if !readiness.Ready {
		_, _ = fmt.Fprintf(errOut, "artel run: проект %s привязан, но не готов к запуску (проверьте artelctl projects readiness --project %s)\n", attachResp.Project.Name, attachResp.Project.ID)
		return app.ProjectSummary{}, app.ProjectReadinessReport{}, 1
	}
	if promptConfirm(reader, out, "Выполнить живую проверку smoke (запустит тестовый ход агента)?", false, opts.nonInteractive) {
		if rc := runOptionalAttachSmoke(ctx, client, attachResp.Project.ID, attachResp.Binding.Version, reader, opts.nonInteractive, out, errOut); rc != 0 {
			return app.ProjectSummary{}, app.ProjectReadinessReport{}, rc
		}
	}
	if attachResp.Binding.Version > 0 {
		v := attachResp.Binding.Version
		readiness.Configured.BindingVersion = &v
	}
	return attachResp.Project, readiness, 0
}

func verifyAttachedReadinessConsistency(proj app.ProjectSummary, binding domain.ProjectACPBinding, readiness app.ProjectReadinessReport, errOut io.Writer) int {
	if proj.Version > 0 && readiness.Project.Version > 0 && readiness.Project.Version != proj.Version {
		_, _ = fmt.Fprintf(errOut, "artel run: политика проекта %s изменилась сразу после привязки (version %d -> %d); повторите запуск\n",
			proj.Name, proj.Version, readiness.Project.Version)
		return 1
	}
	if binding.Version > 0 && (readiness.Configured.BindingVersion == nil || *readiness.Configured.BindingVersion != binding.Version) {
		_, _ = fmt.Fprintf(errOut, "artel run: привязка проекта %s изменилась сразу после attach (ожидалась binding_version=%d); повторите запуск\n",
			proj.Name, binding.Version)
		return 1
	}
	return 0
}

func printAttachRecoveryHint(errOut io.Writer, attachKey string, req app.AttachProjectRequest, endpoint, tokenFile string) {
	flags := []string{"--request-id", shellQuote(attachKey)}
	if req.ProjectID != "" {
		flags = append(flags, "--project", shellQuote(req.ProjectID))
		if req.ExpectedProjectVersion > 0 {
			flags = append(flags, "--expected-project-version", strconv.FormatInt(req.ExpectedProjectVersion, 10))
		}
	} else if req.Name != "" {
		flags = append(flags, "--name", shellQuote(req.Name))
	}
	if req.RootPath != "" {
		flags = append(flags, "--root", shellQuote(req.RootPath))
	}
	flags = append(flags, "--developer", shellQuote(req.Developer.Name))
	if req.Developer.Version != "" {
		flags = append(flags, "--developer-version", shellQuote(req.Developer.Version))
	}
	if req.Coordinator.Name != "" {
		flags = append(flags, "--coordinator", shellQuote(req.Coordinator.Name))
		if req.Coordinator.Version != "" {
			flags = append(flags, "--coordinator-version", shellQuote(req.Coordinator.Version))
		}
	}
	if req.ReviewMode != nil && *req.ReviewMode != "" {
		flags = append(flags, "--review-mode", shellQuote(string(*req.ReviewMode)))
	}
	if req.UpgradeReviewMode {
		flags = append(flags, "--upgrade-review-mode")
	}
	if req.Review != nil && req.Review.Name != "" {
		flags = append(flags, "--review", shellQuote(req.Review.Name))
		if req.Review.Version != "" {
			flags = append(flags, "--review-version", shellQuote(req.Review.Version))
		}
	}
	if req.DeliveryChecks != nil && req.DeliveryChecks.Name != "" {
		flags = append(flags, "--delivery-checks", shellQuote(req.DeliveryChecks.Name))
		if req.DeliveryChecks.Version != "" {
			flags = append(flags, "--delivery-checks-version", shellQuote(req.DeliveryChecks.Version))
		}
	}
	if req.ExpectedHead != "" {
		flags = append(flags, "--expected-head", shellQuote(req.ExpectedHead))
	}
	if req.ExpectedRepoCommonDir != "" {
		flags = append(flags, "--expected-repo-common-dir", shellQuote(req.ExpectedRepoCommonDir))
	}
	if req.ExpectedObjectFormat != "" {
		flags = append(flags, "--expected-object-format", shellQuote(req.ExpectedObjectFormat))
	}
	flags = appendConnectionRecoveryFlags(flags, endpoint, tokenFile)
	_, _ = fmt.Fprintf(errOut, "Для безопасного повтора привязки с тем же ключом выполните:\n  artelctl projects attach %s\n", strings.Join(flags, " "))
}

func runOptionalAttachSmoke(ctx context.Context, client *artelClient, projID string, expectedBindingVersion int64, reader *bufio.Reader, nonInteractive bool, out, errOut io.Writer) int {
	smokeKey := uuid.NewV4().String()
	smokeBody := map[string]any{}
	if expectedBindingVersion > 0 {
		smokeBody["expected_binding_version"] = expectedBindingVersion
	}
	var smokeResp domain.ProjectSmokeReport
	if err := client.postJSONWithTimeout(ctx, artelSmokeHTTPTimeout, "/v1/projects/"+projID+"/smoke", smokeKey, smokeBody, &smokeResp); err != nil {
		var stErr *apiHTTPStatusError
		if errors.As(err, &stErr) && stErr.Status == http.StatusConflict {
			_, _ = fmt.Fprintf(errOut, "artel run: привязка проекта изменилась перед smoke (HTTP 409): %s\n", stErr.Message)
			return 1
		}
		_, _ = fmt.Fprintf(errOut, "artel run: ошибка проверки smoke (key=%s): %v\n", smokeKey, err)
		if !promptConfirm(reader, out, "Продолжить постановку задачи несмотря на ошибку smoke?", false, nonInteractive) {
			return 1
		}
		return 0
	}
	if !smokeResp.OK {
		_, _ = fmt.Fprintf(errOut, "artel run: живая проверка smoke НЕ пройдена (diagnosis=%s): %s\n", smokeResp.Diagnosis, smokeResp.Message)
		if smokeResp.NextAction != "" {
			_, _ = fmt.Fprintf(errOut, "  Рекомендация: %s\n", smokeResp.NextAction)
		}
		if !promptConfirm(reader, out, "Продолжить постановку задачи несмотря на провал smoke?", false, nonInteractive) {
			return 1
		}
	}
	return 0
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func verifyProjectReadyForCreate(ctx context.Context, client *artelClient, projID string, opts runTaskOptions, errOut io.Writer) (app.ProjectReadinessReport, int) {
	var readiness app.ProjectReadinessReport
	if err := client.getJSON(ctx, "/v1/projects/"+projID+"/readiness", &readiness); err != nil {
		_, _ = fmt.Fprintf(errOut, "artel run: не удалось проверить готовность проекта: %v\n", err)
		return app.ProjectReadinessReport{}, 1
	}
	if opts.team && !readiness.Configured.CoordinatorProfileConfigured {
		_, _ = fmt.Fprintln(errOut, "artel run: режим --team недоступен — у проекта не настроен профиль координатора (уберите --team или настройте координатор)")
		return app.ProjectReadinessReport{}, 1
	}
	if readiness.Configured.BindingSource == app.BindingSourceNone ||
		readiness.Configured.BindingSource == app.BindingSourceDurableInvalid ||
		!readiness.Ready {
		_, _ = fmt.Fprintf(errOut, "artel run: проект %s не готов к запуску (binding=%s; проверьте artelctl projects readiness --project %s)\n", projID, readiness.Configured.BindingSource, projID)
		return app.ProjectReadinessReport{}, 1
	}
	proj := readiness.Project
	if proj.ID == "" {
		proj.ID = projID
	}
	if proj.Name == "" {
		proj.Name = projID
	}
	if conflict := checkBoundProjectFlagConflicts(opts, proj, readiness); conflict != "" {
		_, _ = fmt.Fprintf(errOut, "artel run: %s. Для обновления привязки выполните artelctl projects update-binding --project %s%s\n",
			conflict, proj.ID, formatConnFlagsSuffix(opts.endpoint, opts.tokenFile))
		return app.ProjectReadinessReport{}, 1
	}
	return readiness, 0
}

func buildRunRecoveryFlags(opts runTaskOptions, createKey, projID, expectedHead string, projVer, bindingVer int64) []string {
	var flags []string
	if opts.team {
		flags = append(flags, "--team")
	}
	if opts.hasReviewPolicy {
		flags = append(flags, "--review-policy", shellQuote(opts.reviewPolicy))
	}
	if opts.hasReviewMode {
		flags = append(flags, "--review-mode", shellQuote(opts.reviewMode))
	}
	if opts.review != "" {
		flags = append(flags, "--review", shellQuote(opts.review))
	}
	if opts.deliveryChecks != "" {
		flags = append(flags, "--delivery-checks", shellQuote(opts.deliveryChecks))
	}
	if opts.developer != "" {
		flags = append(flags, "--developer", shellQuote(opts.developer))
	}
	if opts.coordinator != "" {
		flags = append(flags, "--coordinator", shellQuote(opts.coordinator))
	}
	flags = append(flags,
		"--request-id", shellQuote(createKey),
		"--project-id", shellQuote(projID),
		"--expected-head", shellQuote(expectedHead),
	)
	if projVer > 0 {
		flags = append(flags, "--expected-project-version", strconv.FormatInt(projVer, 10))
	}
	if bindingVer > 0 {
		flags = append(flags, "--expected-binding-version", strconv.FormatInt(bindingVer, 10))
	}
	return appendConnectionRecoveryFlags(flags, opts.endpoint, opts.tokenFile)
}

func submitRunRequest(ctx context.Context, client *artelClient, proj app.ProjectSummary, readiness *app.ProjectReadinessReport, opts runTaskOptions, expectedHead string, out, errOut io.Writer) int {
	createKey := opts.requestID
	if createKey == "" {
		createKey = uuid.NewV4().String()
	}
	execMode := domain.ExecutionModeDirect
	if opts.team {
		execMode = domain.ExecutionModeCoordinator
	}
	projVer := opts.expectedProjectVersion
	if projVer == 0 && proj.Version > 0 {
		projVer = proj.Version
	}
	bindingVer := opts.expectedBindingVersion
	if bindingVer == 0 && readiness != nil && readiness.Configured.BindingVersion != nil && *readiness.Configured.BindingVersion > 0 {
		bindingVer = *readiness.Configured.BindingVersion
	}
	payload := map[string]any{
		"project_id":     proj.ID,
		"goal":           opts.goal,
		"execution_mode": execMode,
		"expected_head":  expectedHead,
	}
	if opts.hasReviewPolicy {
		payload["review_policy"] = opts.reviewPolicy
	}
	if projVer > 0 {
		payload["expected_project_version"] = projVer
	}
	if bindingVer > 0 {
		payload["expected_binding_version"] = bindingVer
	}
	var created domain.Request
	if err := client.postJSON(ctx, "/acp/v1/requests", createKey, payload, &created); err != nil {
		var stErr *apiHTTPStatusError
		if errors.As(err, &stErr) {
			if stErr.Status == http.StatusConflict {
				_, _ = fmt.Fprintf(errOut, "artel run: конфликт (HTTP 409): %s\n", stErr.Message)
				return 1
			}
			_, _ = fmt.Fprintf(errOut, "artel run: ошибка создания задачи: %v\n", stErr)
			return 1
		}
		_, _ = fmt.Fprintf(errOut, "artel run: потерян ответ от arteld (%v). Для безопасного повтора без дубля выполните:\n", err)
		flags := buildRunRecoveryFlags(opts, createKey, proj.ID, expectedHead, projVer, bindingVer)
		_, _ = fmt.Fprintf(errOut, "  artel run %s -- %s\n", strings.Join(flags, " "), shellQuote(opts.goal))
		return 1
	}
	shortID := created.ShortID
	if shortID == 0 && created.ID != "" {
		var refreshed domain.Request
		if gErr := client.getJSON(ctx, "/acp/v1/requests/"+created.ID, &refreshed); gErr == nil && refreshed.ShortID > 0 {
			shortID = refreshed.ShortID
		}
	}
	if shortID > 0 {
		_, _ = fmt.Fprintf(out, "#%d Задача принята. Можно закрыть терминал.\n", shortID)
	} else {
		_, _ = fmt.Fprintf(out, "Задача %s принята. Можно закрыть терминал.\n", created.ID)
	}
	_, _ = fmt.Fprintf(out, "Проект: %s · Режим: %s · HEAD: %s\n", proj.Name, execMode, shortSHA(expectedHead))
	return 0
}

func runTaskCmd(args []string, in io.Reader, out, errOut io.Writer) int {
	opts, handled, code, errMsg := parseRunTaskArgs(args, out)
	if handled {
		return code
	}
	if errMsg != "" {
		_, _ = fmt.Fprintln(errOut, "artel run:", errMsg)
		return code
	}
	ctx := context.Background()
	var promptReader *bufio.Reader
	if in != nil {
		promptReader = bufio.NewReader(in)
	}
	if opts.requestID != "" && opts.projectID != "" && opts.expectedHead != "" {
		return runTaskRecoveryReplay(ctx, opts, promptReader, out, errOut)
	}
	workDir := opts.root
	if workDir == "" {
		var err error
		workDir, err = os.Getwd()
		if err != nil {
			_, _ = fmt.Fprintln(errOut, "artel run: не удалось определить текущий каталог")
			return 1
		}
	}
	gitInfo, err := inspectLocalGitRepo(ctx, workDir)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel run: %v\n", err)
		return 1
	}
	expectedHead := gitInfo.head
	if opts.expectedHead != "" {
		expectedHead = opts.expectedHead
	}

	client, rc := ensureDaemonReady(ctx, opts, gitInfo.root, promptReader, out, errOut)
	if rc != 0 {
		return rc
	}
	defer client.close()

	proj, readiness, rc := resolveOrAttachRunProject(ctx, client, opts, gitInfo, promptReader, out, errOut)
	if rc != 0 {
		return rc
	}
	if opts.team && !readiness.Configured.CoordinatorProfileConfigured {
		_, _ = fmt.Fprintln(errOut, "artel run: режим --team недоступен — у проекта не настроен профиль координатора (уберите --team или настройте координатор)")
		return 1
	}
	if readiness.Configured.BindingSource == app.BindingSourceDurableInvalid || !readiness.Ready {
		_, _ = fmt.Fprintf(errOut, "artel run: проект %s не готов к запуску (binding=%s; проверьте artelctl projects readiness --project %s)\n", proj.Name, readiness.Configured.BindingSource, proj.ID)
		return 1
	}
	warnBoundProjectReviewPolicy(errOut, proj, readiness, opts.endpoint, opts.tokenFile)
	return submitRunRequest(ctx, client, proj, &readiness, opts, expectedHead, out, errOut)
}

func profileRefName(ref *domain.ProfileRef) string {
	if ref == nil {
		return ""
	}
	return ref.Name
}

func checkBoundProjectFlagConflicts(opts runTaskOptions, proj app.ProjectSummary, readiness app.ProjectReadinessReport) string {
	cfg := readiness.Configured
	if opts.hasReviewMode && domain.ReviewMode(opts.reviewMode) != cfg.ReviewMode {
		return fmt.Sprintf("проект %s уже привязан с review_mode=%s, а указан --review-mode %s", proj.Name, cfg.ReviewMode, opts.reviewMode)
	}
	if opts.review != "" && opts.review != profileRefName(cfg.ReviewProfile) {
		return fmt.Sprintf("проект %s уже привязан с другим профилем ревью (%q), а указан --review %s", proj.Name, profileRefName(cfg.ReviewProfile), opts.review)
	}
	if opts.deliveryChecks != "" && opts.deliveryChecks != profileRefName(cfg.DeliveryChecksProfile) {
		return fmt.Sprintf("проект %s уже привязан с другим профилем проверок (%q), а указан --delivery-checks %s", proj.Name, profileRefName(cfg.DeliveryChecksProfile), opts.deliveryChecks)
	}
	if opts.developer != "" && opts.developer != profileRefName(cfg.DeveloperProfile) {
		return fmt.Sprintf("проект %s уже привязан с разработчиком %q, а указан --developer %s", proj.Name, profileRefName(cfg.DeveloperProfile), opts.developer)
	}
	if opts.coordinator != "" && opts.coordinator != profileRefName(cfg.CoordinatorProfile) {
		return fmt.Sprintf("проект %s уже привязан с координатором %q, а указан --coordinator %s", proj.Name, profileRefName(cfg.CoordinatorProfile), opts.coordinator)
	}
	return ""
}

func formatConnFlagsSuffix(endpoint, tokenFile string) string {
	flags := appendConnectionRecoveryFlags(nil, endpoint, tokenFile)
	if len(flags) == 0 {
		return ""
	}
	return " " + strings.Join(flags, " ")
}

func warnBoundProjectReviewPolicy(errOut io.Writer, proj app.ProjectSummary, readiness app.ProjectReadinessReport, endpoint, tokenFile string) {
	if readiness.Configured.ReviewMode == domain.ReviewModeRevmux {
		return
	}
	hint := ""
	if readiness.Configured.BindingSource == app.BindingSourceDurable && readiness.Configured.BindingVersion != nil {
		hint = fmt.Sprintf(" (включить: artelctl projects update-binding --project %s --expected-binding-version %d --expected-project-version %d --review-mode revmux --review <ПРОФИЛЬ>%s)",
			proj.ID, *readiness.Configured.BindingVersion, proj.Version, formatConnFlagsSuffix(endpoint, tokenFile))
	}
	_, _ = fmt.Fprintf(errOut, "artel run: внимание — проект %s привязан без обязательного revmux (review_mode=%s)%s\n", proj.Name, readiness.Configured.ReviewMode, hint)
}

func runTaskRecoveryReplay(ctx context.Context, opts runTaskOptions, promptReader *bufio.Reader, out, errOut io.Writer) int {
	client, rc := ensureDaemonReady(ctx, opts, "", promptReader, out, errOut)
	if rc != 0 {
		return rc
	}
	defer client.close()
	var rec store.MutationReceiptStatus
	recFound := client.getJSON(ctx, "/acp/v1/receipts/"+opts.requestID, &rec) == nil && rec.Found
	proj := app.ProjectSummary{ID: opts.projectID, Name: opts.projectID}
	var readinessPtr *app.ProjectReadinessReport
	if !recFound {
		// No committed receipt exists yet: enforce the same direct/team readiness,
		// bound-project flag conflict guards, and review warning as a fresh create.
		rd, rc := verifyProjectReadyForCreate(ctx, client, opts.projectID, opts, errOut)
		if rc != 0 {
			return rc
		}
		if rd.Project.ID != "" {
			proj = rd.Project
		}
		readinessPtr = &rd
		warnBoundProjectReviewPolicy(errOut, proj, rd, opts.endpoint, opts.tokenFile)
	}
	return submitRunRequest(ctx, client, proj, readinessPtr, opts, opts.expectedHead, out, errOut)
}

func resolveOrAttachRunProject(ctx context.Context, client *artelClient, opts runTaskOptions, gitInfo localGitInfo, promptReader *bufio.Reader, out, errOut io.Writer) (app.ProjectSummary, app.ProjectReadinessReport, int) {
	projects, err := client.listProjects(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel run: не удалось получить список проектов: %v\n", err)
		return app.ProjectSummary{}, app.ProjectReadinessReport{}, 1
	}
	proj, found := findProjectByRoot(projects, gitInfo.root)
	if !found {
		return attachUnboundProject(ctx, client, opts, gitInfo, nil, promptReader, out, errOut)
	}
	var readiness app.ProjectReadinessReport
	if err := client.getJSON(ctx, "/v1/projects/"+proj.ID+"/readiness", &readiness); err != nil {
		_, _ = fmt.Fprintf(errOut, "artel run: не удалось проверить готовность проекта %s: %v\n", proj.Name, err)
		return app.ProjectSummary{}, app.ProjectReadinessReport{}, 1
	}
	if readiness.Configured.BindingSource == app.BindingSourceNone {
		return attachUnboundProject(ctx, client, opts, gitInfo, &proj, promptReader, out, errOut)
	}
	if conflict := checkBoundProjectFlagConflicts(opts, proj, readiness); conflict != "" {
		_, _ = fmt.Fprintf(errOut, "artel run: %s. Для обновления привязки выполните artelctl projects update-binding --project %s\n", conflict, proj.ID)
		return app.ProjectSummary{}, app.ProjectReadinessReport{}, 1
	}
	return proj, readiness, 0
}
