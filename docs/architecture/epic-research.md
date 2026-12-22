# Безопасный исследовательский ход через общий ACP (2Б и 2В)

Документ описывает внутренний контракт вызова, модель изоляции ОС, порядок проверки результата, границы доверия, интеграцию с общей очередью фоновых операций и остаточные ограничения изолированного исследовательского хода до утверждения плана эпика.

Связанные документы — [действующая архитектура](README.md), [целевая архитектура](target.md), [первые этапы локального эпика](../plans/completed/20261218-local-epic.md) и [план стыковки 2В](../plans/completed/20261220-epic-research-queue.md).

## Назначение и граница ответственности

Исполнитель `app.ResearchExecutor` выполняет ровно один исследовательский ход чтения в изолированной временной копии Git на закреплённом полном SHA через общий протокол ACP v1. На этапе 2В поверх него подключена общая очередь фоновых операций (`background_operations`, схема SQLite v31) и явный владельческий маршрут `artelctl epic-goals research`.

- **Изолированный исполнитель (2Б).** Готовит временный detached worktree без рабочей ветки и без исполнения внешних Git-фильтров. Выбирает границу изоляции из приватной конфигурации проекта. По умолчанию использует штатную песочницу отдельно доверенного адаптера. При явном выборе Landlock изолирует адаптер и потомков на уровне ОС до запуска. Запускает новую сессию ACP с инструкцией режима чтения (`ARTEL_ACP_MODE=read_only`), подтверждает остановку всего дерева процессов, выполняет независимую пост-проверку Git и адресно удаляет только собственные временные каталоги.
- **Очередь фоновых операций и стыковка с целью эпика (2В).** Вводит общий учёт слотов и состояний в `background_operations` (`internal/domain/background_operations.go`, `internal/store/background_operations.go`) и привязку попыток к цели в `epic_research_attempts` с ограничением не более одной активной попытки на цель. Подключает обобщённый диспетчер `app.BackgroundOperations` (`internal/app/background_operations.go`) и обработчик `app.EpicResearchQueueHandler` (`internal/app/epic_research_queue.go`) с проверкой свежести в `BeforePrompt`, строгим разбором одного JSON-объекта предложения и атомарной записью через `Store.AcceptEpicResearch`. Открывает владельцу отдельный маршрут `POST /acp/v1/projects/{project}/epic-goals/{goal}/research` и команду `artelctl epic-goals research`.
- **Обычная разработка не меняется.** `acp.Run`, карточки, `revmux` и ручной путь `create → propose → decide` сохраняют прежнее поведение. Исследование запускается только явной командой владельца и никогда не активируется автоматически для обычных карточек или при `create`, `propose` и `decide`.

## Точка интеграции для инициатора

Инициатор из ядра вызывает `(*app.ResearchExecutor).Run(ctx, app.ResearchRequest)` (`internal/app/epic_research.go`). `ForbiddenRoots` защищает размещение рабочих копий. `PrivateReadDeniedPaths` используется при проверке путей обоих режимов и ограничивает чтение в Landlock. Общие установленные бинарники, такие как `agy`, можно переиспользовать в разных профилях. В native доступ команд ограничивает доверенный адаптер.

```go
exec := &app.ResearchExecutor{
    DataDir:                paths.DataDir,
    ForbiddenRoots:         app.WorkspaceForbiddenRoots(paths, instance, acpCfg),
    PrivateReadDeniedPaths: app.ResearchPrivateDeniedPaths(paths, instance, acpCfg),
    CleanupLock:            cleanupLock,
    LockProject:            workspacesLockFunc, // опционально: общая per-project блокировка Git
}

outcome, err := exec.Run(ctx, app.ResearchRequest{
    ProjectRoot:           project.RootPath,
    ExpectedRepoCommonDir: pinnedRepoCommonDir, // опционально; сверяется при непустом значении
    PinnedSHA:             pinnedCommitSHA,     // полный канонический SHA (40 для sha1, 64 для sha256)
    Mode:                  acp.ResearchLandlock, // только при явном выборе в конфигурации
    Profile:               projectACP.Coordinator,
    Prompt:                researchTaskPrompt,
    AllowedReadPaths:      extraAdapterReadPaths, // опционально: пути самого адаптера вне /usr
    Timeout:               time.Duration(acpCfg.TurnTimeoutSeconds) * time.Second,
    MaxOutputBytes:        acp.DefaultResearchMaxOutputBytes,
    BeforePrompt:          beforePromptCallback,  // опционально: синхронный колбэк до session/prompt
})
```

### Входной контракт (`app.ResearchRequest`)

| Поле | Требование |
| --- | --- |
| `ProjectRoot` | Канонический абсолютный каталог без симлинков, верхний уровень non-bare Git-репозитория |
| `ExpectedRepoCommonDir` | Если задан, должен совпадать с каноническим `--git-common-dir` репозитория |
| `PinnedSHA` | Полный канонический SHA существующего commit-объекта формата репозитория |
| `Mode` | Режим из сохранённой привязки попытки, `native` или `landlock` |
| `SandboxOption` | Обязательная именованная опция для `native` |
| `Profile` | Валидный профиль ACP (`Command`, `Model`, опциональные `Level`/`Options`); поддержка конкретного CLI не зашивается в ядро |
| `Prompt` | Непустая UTF-8 инструкция задачи; исполнитель добавляет обязательный префикс режима чтения с `PinnedSHA` |
| `AllowedReadPaths` | Опциональные канонические пути только для чтения (например, каталог/скрипт адаптера вне `/usr`), не пересекающиеся с защищёнными корнями, `PrivateReadDeniedPaths` и каталогом управляемых worktree (`<DataDir>.worktrees`); широкие корни (`/`, `/tmp`, `/var/tmp`, `/home`, `/etc`, `/proc`, `/dev`) отклоняются |
| `Timeout` | Положительный таймаут (по умолчанию `300s`, предел `3600s`), ограничивающий `turnCtx` поверх родительского `ctx` |
| `MaxOutputBytes` | Предел собираемого текста `agent_message_chunk` (по умолчанию `256 KiB`, предел `1 MiB`) |
| `BeforePrompt` | Опциональный синхронный колбэк `func(ctx context.Context, sessionID string, info acp.SessionInfo) error`, вызываемый с ограниченным `turnCtx` после `session/new` и подтверждения параметров профиля, строго до отправки `session/prompt`. Возврат ненулевой ошибки или истечение `turnCtx` прерывает ход до промпта, запускает reaping и очистку |

### Выходной контракт (`app.ResearchOutcome`), таймауты и отмена

`ResearchExecutor.Run` возвращает непустой `ResearchOutcome{BaseRevision, RepoCommonDir, Output, Observation}` **только** при выполнении всех условий:

1. Пройден preflight выбранного режима (`acp.ProbeResearchMode`) до создания временного worktree и запуска адаптера: для `native` подтверждён надзор за потомками без проверки Landlock, для `landlock` подтверждены и надзор, и Landlock/seccomp, неизвестный режим отклоняется.
2. Временный detached worktree создан без небезопасных внешних Git-фильтров и прошёл стартовую сверку.
3. Адаптер завершил свежую сессию ACP (`session/new`, без `session/load`) со `stopReason == "end_turn"` и выдал непустой валидный UTF-8 текст из своей `sessionId` в пределах `MaxOutputBytes` (без битых байт UTF-8 и непарных UTF-16 суррогатов).
4. Супервизор завершился с кодом `0` и явно подтвердил reaping всех потомков (`descendants_reaped == true`) после `Wait4 == ECHILD`. Завершение `session/prompt` со `stopReason == "end_turn"` со стороны адаптера и штатный выход супервизора с кодом `0` после reaping различаются: адаптер может оставаться живым в ожидании stdin до закрытия трубы супервизором, но результат допустим только после обоих подтверждений.
5. `turnCtx` не отменён и его срок не истёк ни после завершения ACP/reaping, ни во время `VerifyClean`, ни после очистки. При истечении `turnCtx` выставляется `Observation.FailureKind = acp.FailureTimeout`, а результат не выдаётся.
6. Независимая пост-проверка `worktree.ResearchWorktree.VerifyClean(turnCtx)` подтвердила сохранность идентичности worktree/`.git`/`AdminGitDir`, отсутствие небезопасных Git-фильтров, отсоединённый `HEAD == PinnedSHA` и пустой `git status --porcelain --untracked-files=all`.
7. Однократная адресная очистка временного detached worktree, его admin-каталога и временных каталогов завершилась без ошибок в пределах окна ожидания вызывающей стороны (`15s` на захват per-project блокировки Git). Бюджет ожидания вызывающей стороны отделён от жизненного цикла самой очистки: если per-project блокировка (внутренняя или переданная через `LockProject`) удерживается конкурирующей операцией дольше бюджета ожидания, `Run` возвращает `worktree.ErrResearchCleanupFailed` с пустым `Output`, при этом запущенная горутина очистки сохраняет ответственность, дожидается освобождения блокировки через `context.WithoutCancel` независимо от отмены хода, выполняет `wt.Cleanup` ровно один раз и освобождает блокировку.

При нарушении любого условия возвращается ошибка, а `ResearchOutcome.Output` всегда пуст (`""`). Валидацию доменной структуры предложения и атомарное сохранение версии выполняет обработчик очереди `EpicResearchQueueHandler` (2В).

## Очередь фоновых операций и стыковка 2В

- **Разделение общих фоновых операций и конкретных видов (схема v31).** Таблица `background_operations` хранит общие поля (`id`, `kind`, `project_id`, `workspace`, `state`, `claim`, `reason_code`, `queue_turn`, временные отметки и индекс `background_operations_project_turn`). Таблица `epic_research_attempts` хранит привязку к цели эпика (`operation_id`, `goal_id`, `project_id`, `expected_version`, `decision_id`, `repo_common_dir`, `base_sha`, `produced_version`, `active`, `research_mode`, `profile_fingerprint`) с частичным уникальным индексом по `goal_id WHERE active = 1`. Учёт слотов проекта и общего корня (`countProjectActiveTx`, `countWorkspaceActiveTx`, `resolveWorkspaceLimitTx`, `projectActiveSlotsCount`) считает все активные строки (`setup` и `running`) независимо от `kind`. Общий лимит `max_concurrent_requests` и порядок `queue_turn` делятся с обычными ходами ACP и раундами `revmux`.
- **Явное подключение обработчиков.** `ACPWorkers.projectSlot` не зависит от деталей конкретного вида работ и обращается к интерфейсу `app.BackgroundWorkRunner` (`app.BackgroundOperations` и `WithEpicResearch`). Только явно зарегистрированные обработчики включают выбор своего вида в `ClaimProjectWork` (`supportedBackgroundOperationKinds`, по умолчанию `IncludeResearch=false`). Неизвестные виды в `queued` не захватываются и не блокируют соседей. При попытке запустить незарегистрированный вид диспетчер возвращает `app.ErrUnsupportedBackgroundWork`. Новые виды фоновых операций подключаются отдельным обработчиком и таблицей своих данных без переписывания учёта слотов и восстановления.
- **Постановка через HTTP и CLI (`POST /acp/v1/projects/{project}/epic-goals/{goal}/research`).** Сначала проверяются права владельца, `Idempotency-Key` и тело `{"expected_version": N}` (`N >= 0`, неизвестные поля отклоняются с `HTTP 400`). Точный повтор по ключу и вводу возвращает сохранённую квитанцию с исходным `base_sha` **до** обращения к изменяемому Git, профилю исследования и проверки возможностей хоста (надзора и изоляции), даже если надзор или изоляция стали недоступны позднее. Для новой попытки проверяются состояние проекта и цели, единое правило возможностей выбранного режима (`acp.ProbeResearchMode`: надзор для `native` без проверки Landlock; надзор и изоляция ОС для `landlock`), и Git. В очередь записываются режим и отпечаток профиля, включая канонический исполняемый путь и содержимое отдельного несекретного файла политики native. Недоступный профиль, надзор или изоляция дают `HTTP 409` до записи новой операции. Ручной `propose` остаётся доступным, а обычная разработка не зависит от проверок исследования.
- **Выполнение и атомарная приёмка (`EpicResearchQueueHandler`).**
  1. `ClaimProjectWork` сверяет корень проекта с `projects.root_path`, проверяет актуальность цели, версии и решения и переводит попытку из `queued` в `setup` с уникальным `claim` и строгой проверкой `RowsAffected() == 1`.
  2. Перед подготовкой временной копии, при запуске адаптера и повторно в `BeforePrompt` проверяется то же правило возможностей выбранного режима (`acp.ProbeResearchMode`), а перед запуском и в `BeforePrompt` сверяется отпечаток режима и профиля. У попыток v30 пустой отпечаток допускается только при явно включённом Landlock. В `BeforePrompt` повторно проверяются надзор и требуемая режимом изоляция, `InspectProject` (`RepoCommonDir`), активный `claim`, версия и решение цели. При потере надзора или изоляции до подготовки копии либо прямо перед `BeforePrompt` попытка завершается как `failed` (`isolation_unavailable`) без отправки `session/prompt` и без сохранения предложения. После прохождения проверок `StartEpicResearchPrompt` атомарно переводит попытку из `setup` в `running`. Этот переход фиксирует разрешение и возможную отправку `session/prompt`, и используется для выбора состояния, из которого завершается попытка. После записи `running` клиент ещё проверяет допуск к записи промпта. При устаревании цели запрос модели не отправляется, а попытка завершается как `superseded` (`goal_version_changed` или `goal_decision_changed`).
  3. После успешного `ResearchOutcome` (с подтверждёнными `BaseRevision`, `RepoCommonDir`, reaping, `VerifyClean` и очисткой) ядро разбирает строго один UTF-8 JSON-объект с точными полями `goal`, `boundaries`, `criteria` и `delivery_scope` (глубина вложенности до 16, без дублирующихся и неизвестных ключей и без лишних данных).
  4. `Store.AcceptEpicResearch` требует действующий `Claim` без обхода и использует внутренний ключ квитанции `"epic-research-result:" + attempt_id`, что исключает коллизию с клиентскими UUID `Idempotency-Key`. В одной транзакции записываются версия `N+1` (`created_by = "coordinator"`, `research_turn_id`, `research_base_sha`), квитанция результата и завершение попытки (`background_operations.state = 'succeeded'`, в API отображается как `proposed`).
- **Сбои и восстановление после перезапуска.**
  - Обычные сбои завершают попытку со статусом `failed` (с безопасным `reason_code` без сырого вывода модели, путей и секретов) или `superseded`. Слот сразу освобождается для независимой работы без автоматического повтора.
  - При `acp.ErrCleanupPending` ошибка возвращается напрямую в `ACPWorkers`. Слот не освобождается, защита `CleanupLock` сохраняется, а небезопасная выдача останавливается.
  - После захвата `CleanupLock` функция `RecoverACP` оставляет `queued`-попытки в очереди и переводит прерванный `setup` в `failed` (`daemon_restart_before_prompt`). Для прерванного `running` она проверяет наличие версии с `research_turn_id = attempt_id`. При наличии версии фиксируется `proposed`, иначе фиксируется `unknown` (`daemon_restart_outcome_unknown`) без слепого повтора на той же версии. При старте `arteld` или `ACPWorkers.Run` сверяет `queued`-попытки с проектами с настроенным координатором (`ServicedCoordinatorProjectsFromACP`). При отключённом ACP или отсутствующем профиле ожидающая попытка завершается как `failed` (`acp_not_configured` или `coordinator_profile_not_configured`).

### Типизированные ошибки

- `acp.ErrResearchPolicyUnconfirmed`, `acp.ErrResearchPolicyLost`, `acp.ErrResearchSessionRefused` — отказ подтверждения политики, замеченный сброс или отказ создания native-сессии.
- `acp.ErrResearchSupervisionUnavailable` — недоступен интерфейс надзора за дочерними процессами (`/proc/thread-self/children` или `PR_GET_CHILD_SUBREAPER`/`PR_SET_CHILD_SUBREAPER`) в preflight либо при фактическом запуске супервизора (код выхода `126`). В очереди попытка завершается как `failed` с `reason_code = "isolation_unavailable"`.
- `acp.ErrIsolationUnavailable` — неизвестный режим исследования либо недоступны требования изоляции ОС (не-Linux, неподдерживаемая архитектура, Landlock ABI < 9, недоступен seccomp-фильтр, пересечение системного пути чтения с защищёнными/запрещёнными корнями или отказ применения в супервизоре с кодом `125`).
- `acp.ErrCleanupPending` — супервизор не подтвердил reaping всех потомков (аварийный выход, таймаут или отсутствие квитанции `descendants_reaped`). Пост-проверка Git не выполняется, оба флага повтора setup сбрасываются, результат не выдаётся.
- `acp.ErrOutputTooLarge` — поток `agent_message_chunk` превысил `MaxOutputBytes`.
- `acp.ErrInvalidResearchOutput` — исходные байты `agent_message_chunk` содержат невалидный UTF-8 или непарный UTF-16 суррогат.
- `worktree.ErrUnsafeGitFilter` — в локальной или подключаемой (`include`/`includeIf`) конфигурации Git заданы внешние фильтры `filter.*.smudge`, `filter.*.clean` или `filter.*.process`.
- `app.ErrResearchVerifyFailed` (оборачивает `worktree.ErrResearchWorktreeDirty`, `worktree.ErrResearchHeadChanged`, `worktree.ErrWorkspaceReplaced`, `worktree.ErrUnsafeGitFilter` и др.) — независимая пост-проверка выявила изменение файлов, индекса, `HEAD`, подмену копии, появление фильтра или ошибку ожидания Git (`exec.ErrWaitDelay`).
- `app.ErrEmptyResearchOutput` — ход завершился `end_turn` без содержательного текста.
- `worktree.ErrResearchCleanupFailed`, `app.ErrResearchRuntimeCleanup` — не удалось безопасно удалить временную копию или runtime-каталог.

## Жизненный цикл и политика Git-конфигурации

1. **Preflight выбранного режима (`acp.ProbeResearchMode`)** выполняется по одному правилу при постановке через HTTP (после проверки точного повтора), до подготовки временной копии, при прямом вызове `acp.RunResearch` и повторно в `BeforePrompt` до отправки запроса модели. Режим `native` проверяет только интерфейс надзора за потомками (`PR_GET_CHILD_SUBREAPER` и `/proc/thread-self/children`) без проверки Landlock; режим `landlock` проверяет и надзор, и изоляцию ОС (Landlock ABI ≥ 9 и seccomp-BPF); неизвестный режим отклоняется (`ErrIsolationUnavailable`). Предварительная проверка отсекает недоступную среду раньше, но не гарантирует, что запуск удастся: супервизор при фактическом старте независимо включает `PR_SET_CHILD_SUBREAPER` (выход `126` при отказе) и для `landlock` применяет Landlock + seccomp-BPF (выход `125` при отказе).
2. **Подготовка временного detached worktree и политика фильтров (`internal/worktree/research.go`)**:
   - Для всех Git-команд исследовательского контура (проверка фильтров, подготовка, сверка, очистка) используется единое очищенное окружение `researchGitEnv`, удаляющее все унаследованные переменные `GIT_*` (включая `GIT_CONFIG`, чтобы исключить перенаправление `git config`), отключающее системную и глобальную конфигурации (`GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`), а также хуки и fsmonitor (`-c core.hooksPath=/dev/null`, `-c core.fsmonitor=false`). Локальная конфигурация репозитория `.git/config` (и её `include`/`includeIf`) продолжает читаться Git, поэтому перед материализацией файлов действует двухфазная защита от фильтров:
     1. проверка эффективной конфигурации в `ProjectRoot` (`git config --list -z`) на наличие непустых `filter.*.smudge`, `filter.*.clean`, `filter.*.process`;
     2. создание detached worktree без материализации файлов (`git worktree add --no-checkout --detach -- <path> <PinnedSHA>`) в эксклюзивно зарезервированный каталог под `<DataDir>.worktrees/.research/<uuid>`;
     3. немедленная сверка до материализации: неизменность `dev/ino` зарезервированного каталога, фактический `--show-toplevel == <path>`, `--git-common-dir == <RepoCommonDir>`, `--git-dir == <AdminGitDir>` внутри `<RepoCommonDir>/worktrees/` и `gitdir`-backpointer (защита от подмены корня через `extensions.worktreeConfig` / повторяющийся `core.worktree`);
     4. повторная проверка эффективной конфигурации внутри созданного `<path>` (`git -C <path> config --list -z`) для отлова условных `[includeIf "gitdir:..."]`, действующих только в каталоге worktree;
     5. материализация дерева с явной привязкой `--git-dir=<AdminGitDir> --work-tree=<path>` (`git checkout --force --detach <PinnedSHA>`), повторная сверка `dev/ino` каталога, `.git` и `<AdminGitDir>`, запись маркера владения `artel-workspace-id`.
   - Если создание копии прервано до записи `HEAD`, Git может ещё не распознавать её как репозиторий. Очистка проверяет идентичность зарезервированного каталога и читает ссылку `.git` напрямую. Пока ссылки нет, имя каталога помогает найти возможную запись в `worktrees`. Удалять её разрешено только после проверки обратной ссылки `gitdir` на эту копию. При неоднозначности или подмене исполнитель возвращает `ErrResearchCleanupFailed` и сохраняет неподтверждённую запись.
3. **Чистое временное окружение** — под `<DataDir>.worktrees/.research-runtime/<uuid>` создаются пустые приватные (`0700`) каталоги `home` и `tmp`. Landlock получает созданный `home` и закрывает доступ к `Profile.Home`. Native получает отдельный постоянный `Profile.Home` с политикой и авторизацией владельца. Artel очищает только собственный временный runtime. При ошибке создания runtime-каталога используется тот же путь однократной блокируемой очистки worktree (включая отложенное доочищение после освобождения занятого лока проекта), а ошибка очистки объединяется с первичной ошибкой.
4. **Супервизор и изоляция ОС (`internal/acp/research.go`, `internal/acp/isolation_linux.go`)** — отдельный вход `arteld-acp-research-supervisor` в `acp.SupervisorEntrypoint()`:
   - включает `PR_SET_CHILD_SUBREAPER` на процесс супервизора;
   - для native запускает доверенный адаптер под общим надзором и передаёт ему ответственность за песочницу команд;
   - для Landlock запускает адаптер с выделенного нелидерского потока ОС (`TID != PID`, закреплённого через `runtime.LockOSThread()` без `UnlockOSThread()`), сохраняя главный поток супервизора вне домена Landlock адаптера; на этом потоке устанавливаются `PR_SET_NO_NEW_PRIVS`, Landlock (файловый allow-list + `LANDLOCK_ACCESS_FS_RESOLVE_UNIX` + `LANDLOCK_SCOPE_SIGNAL | LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET`), seccomp-BPF и только затем вызывается `os.StartProcess(Setpgid: true)`. При сбое изоляции супервизор завершается с кодом `125` до `os.StartProcess`;
   - передаёт только минимальное окружение (`HOME`, `TMPDIR`, фиксированный `PATH=/usr/local/bin:/usr/bin:/bin`, `GIT_OPTIONAL_LOCKS=0`, `GIT_TERMINAL_PROMPT=0`, `GIT_NO_LAZY_FETCH=1`, `GIT_NO_REPLACE_OBJECTS=1`, `ARTEL_ACP_MODE=read_only`) и только стандартные дескрипторы (без `ARTEL_OWNER_TOKEN`, `ARTEL_ACP_CLI`, `ARTEL_ACP_ENDPOINT`, `ARTEL_ACP_REQUEST`, `ARTEL_REQUEST_CREDENTIAL_FILE` и файла гранта).
5. **Подтверждённый reaping потомков** — при нормальном выходе, отмене, таймауте или сбое супервизор завершает группу `-adapter.Pid` и адаптер (`SIGKILL`), затем безусловно выполняет `reapDescendants()` до `Wait4 == ECHILD` (включая `setsid`-потомков) и лишь после этого записывает квитанцию `{"descendants_reaped": true}` в служебный канал статуса и завершается с кодом `0`.
6. **Независимая пост-проверка Git (`VerifyClean`)** — запускается только после подтверждённого reaping и с использованием строгого `gitRunResearchRO` (где `exec.ErrWaitDelay` считается ошибкой во всех запросах идентичности, списка worktree, `HEAD` и `status`): проверяет неизменность `dev/ino` worktree/`.git`, маркера `AdminGitDir` и `RepoCommonDir`, отсутствие небезопасных Git-фильтров, строго отсоединённый `HEAD == PinnedSHA` и пустой `git status --porcelain --untracked-files=all`.
7. **Адресная очистка (`Cleanup`)** — выполняется ровно один раз на любом исходе (как после хода, так и при раннем сбое создания runtime-каталога). Приватный runtime-каталог (`HOME`/`TMPDIR`) удаляется немедленно без захвата блокировки проекта. Удаление временного detached worktree и его admin-каталога выполняется под per-project блокировкой (внутренней или `LockProject`) через `context.WithoutCancel`: если блокировка занята дольше окна ожидания вызывающей стороны (`15s`), `Run` немедленно отказывает с `worktree.ErrResearchCleanupFailed` и пустым `Output`, но фоновая горутина очистки не отменяется — после освобождения блокировки она однократно выполняет `wt.Cleanup` (с собственным лимитом Git-команд `15s`) и гарантированно освобождает блокировку. Перед `git worktree add` каталог эксклюзивно резервируется (`mkdir 0700`) с фиксацией `dev/ino`, а после `finalize` дополнительно фиксируются `dev/ino` файла `.git` и маркер `AdminGitDir`. И при штатной, и при частичной очистке перед каждым разрушительным шагом (включая повторную сверку после `git worktree remove`) проверяется совпадение `dev/ino`, отсутствие симлинков и `gitdir`-backpointer/маркер; при подмене каталога чужие данные сохраняются, а ошибка очистки объединяется с основной. Глобальный `git worktree prune` никогда не вызывается; пользовательские правки, ветки и чужие worktree сохраняются.

## Требования ОС и границы доверия

### Требования ОС

- **Поддерживаемые платформы:** Linux `amd64` и Linux `arm64`.
- **Оба режима:** `PR_SET_CHILD_SUBREAPER` и `/proc/thread-self/children`.
- **Явно выбранный Landlock:**
  - включённый LSM **Landlock ABI ≥ 9** (требуется для `LANDLOCK_ACCESS_FS_RESOLVE_UNIX`, `LANDLOCK_ACCESS_FS_REFER`, `LANDLOCK_ACCESS_FS_TRUNCATE`, `LANDLOCK_ACCESS_FS_IOCTL_DEV`, `LANDLOCK_SCOPE_SIGNAL` и `LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET`);
  - поддержка **seccomp-BPF** (`SECCOMP_GET_ACTION_AVAIL` для `SECCOMP_RET_ERRNO`).
- При отсутствии надзора (в любом режиме) или изоляции ОС (в режиме `landlock`) новая постановка в очередь отклоняется с `HTTP 409` без создания операции, а уже поставленная попытка завершается без вызова модели (`failed`, `isolation_unavailable`) и без смены режима; ручной путь `propose` и точный повтор ранее подтверждённой операции сохраняются, а обычная разработка не зависит от проверок исследования. Предварительная проверка не заменяет фактические проверки при старте супервизора и не гарантирует, что запуск удастся, если условия хоста изменились позже.

### Граница доверия native

Владелец явно доверяет установленному адаптеру с отдельным постоянным приватным HOME и указывает именованную опцию песочницы. Процесс ACP работает с обычными правами пользователя демона и сам использует настроенную авторизацию. Artel передаёт минимальную среду и удерживает надзор за процессами. Файловые и сетевые ограничения команд обеспечивает адаптер. `projects readiness` проверяет обычные роли. При постановке исследования в очередь Artel проверяет HOME, исполняемый файл и файл политики native без запуска адаптера. Переговоры ACP подтверждают выбранные параметры со слов адаптера. Фактическое применение ограничений проверяется отдельно на используемом профиле.

Клиент читает stdout одним читателем, в том числе пока `BeforePrompt` проверяет Git и фиксирует `running`. После подтверждения назначенных опций обновления конфигурации текущей сессии должны сохранять подтверждённую идентичность режима песочницы. Замеченная потеря политики до допуска к записи отменяет отправку. Замеченная потеря во время хода останавливает процесс и отбрасывает вывод, даже если адаптер успел вернуть часть предложения. Действие этой проверки ограничено сообщениями, которые клиент обработал. Своевременное сообщение о смене политики зависит от адаптера.

### Границы доверия (Landlock + seccomp-BPF)

- **Чтение и выполнение (строгий allow-list, без права записи):**
  - временный detached worktree (`Workspace`) — только файлы закреплённой ревизии (при прямом `RunResearch` запрещено пересечение `Workspace` с `ProjectRoot` и `RepoCommonDir`);
  - исполняемый файл адаптера (вне репозитория, `<DataDir>.worktrees` и `PrivateReadDeniedPaths`) и явно перечисленные `AllowedReadPaths`;
  - минимальный набор системных runtime-путей (`/usr`, `/bin`, `/sbin`, `/lib`, `/lib64`, `/etc/ld.so.*`, `/etc/ssl`, `/etc/ca-certificates`, `/etc/alternatives`, `/etc/resolv.conf`, `/etc/hosts`, `/etc/nsswitch.conf`, `/etc/passwd`, `/etc/group`, `/etc/localtime`, `/etc/timezone`, `/etc/gitconfig`, `/proc/sys`, `/proc/cpuinfo`, `/proc/meminfo`, `/dev/zero`, `/dev/urandom`, `/dev/random`); перед запуском каждый существующий путь и его каноническая цель (`EvalSymlinks`, включая алиасы вроде `/bin -> /usr/bin`) сверяются на отсутствие пересечений с `ProjectRoot`, `RepoCommonDir`, `Workspace`, `ManagedWorktreesRoot`, `HomeDir`, `TempDir` и `DeniedPaths`, при пересечении ход отклоняется до старта (`ErrIsolationUnavailable`).
- **Запись (строгий allow-list):**
  - только приватные каталоги конкретного хода `HOME` и `TMPDIR` (под `.research-runtime/<uuid>`) и файловое правило `READ|WRITE|TRUNCATE` для `/dev/null`.
- **Закрыто и от чтения, и от записи:**
  - общий Git-каталог (`RepoCommonDir`, включая локальный `config` с потенциальными секретами в remote URL / `http.extraHeader`, `HEAD`, `refs/`, `objects/` и метаданные других worktree в `worktrees/<other>`); все проверки Git выполняются исключительно доверенным ядром Artel;
  - исходная рабочая копия проекта (`ProjectRoot`, включая незакоммиченные правки владельца);
  - каталог БД демона (`DataDir`), файл владельческого токена (`TokenFile`), каталог грантов (`GrantDir`), `ReviewsRoot`, `Review.ConfigDir`, `Review.Home`, `Profile.Home`, соседние рабочие копии под `<DataDir>.worktrees`, `/tmp`, `/var/tmp` и домашний каталог пользователя ОС.
- **Изоляция сигналов и Unix-сокетов (Landlock ABI ≥ 9):**
  - `LANDLOCK_ACCESS_FS_RESOLVE_UNIX` включён в обрабатываемые права без разрешения внешних путей и блокирует (`EACCES`) подключение адаптера и его потомков к внешним файловым Unix-сокетам (например, локальным сокетам демонов и наблюдателей);
  - `LANDLOCK_SCOPE_SIGNAL` запрещает (`EPERM`) отправку сигналов из изолированного дерева (адаптера и всех его потомков) процессу супервизора и демону вне домена Landlock; неограниченный главный поток супервизора сохраняет право завершать и собирать (`reapDescendants`) всё дерево, включая `setsid`-потомков;
  - `LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET` блокирует подключение к абстрактным Unix-сокетам вне домена.
- **Защита метаданных, лимитов и ABI (seccomp-BPF):**
  - на `amd64` системные вызовы x32 ABI (`nr >= 0x40000000`) и чужая архитектура ABI завершаются `SECCOMP_RET_KILL_PROCESS` до сравнения с нативными номерами; на `arm64` проверяется `AUDIT_ARCH_AARCH64`;
  - `prlimit64` ограничен операциями над самим процессом (`pid == 0`): штатные запросы собственных лимитов среды исполнения сохраняются, а чтение или изменение лимитов супервизора и любых других процессов (`pid != 0`) возвращает `EACCES`;
  - блокируются (`EACCES`) `chmod`/`fchmod`/`fchmodat`/`fchmodat2`, `chown`/`fchown`/`lchown`/`fchownat`, `utime`/`utimes`/`futimesat`/`utimensat`, `*setxattr*`/`*removexattr*`, а также `io_uring_setup`, `ptrace`, `process_vm_readv`, `process_vm_writev`, `mount`, `umount2`, `pivot_root`, `unshare`, `setns`.

## Остаточные ограничения

1. **Надзор за процессами требует Linux.** Landlock дополнительно требует ABI ≥ 9 и seccomp-BPF. Native может работать на Linux без Landlock.
2. **Сетевая изоляция не вводится в 2Б.** Реальному ACP-адаптеру при живом запуске требуется доступ к API модели; ограничение сети и политик провайдера остаются зоной конфигурации адаптера/хоста.
3. **В режиме Landlock seccomp блокирует `chmod`/`utimes`/`chown`/`xattr` на уровне процесса.** Поскольку seccomp-BPF не проверяет пути в памяти без гонок TOCTOU, эти вызовы возвращают `EACCES` повсеместно, включая временные `HOME`/`TMPDIR`. Адаптер должен задавать права при создании файлов (`open` с `O_CREAT`).
4. **Репозитории с внешними Git-фильтрами отклоняются.** Локальные или подключаемые через `include`/`includeIf` фильтры `filter.*.smudge`/`.clean`/`.process` отклоняются до checkout (`worktree.ErrUnsafeGitFilter`), чтобы исключить исполнение произвольных команд и раскрытие секретов на этапе материализации.
5. **Режим Landlock закрывает прямой доступ адаптера к `RepoCommonDir`.** Адаптер читает файлы закреплённой ревизии в `Workspace`; команды `git` внутри адаптера, требующие чтения `RepoCommonDir`, получают отказ доступа, а проверки Git выполняет доверенное ядро.
6. **Дополнительные пути для Landlock.** Если реальный ACP-адаптер установлен вне системных каталогов, вызывающая сторона явно передаёт его установочный каталог (без секретов и вне защищённых/запрещённых корней) в `ResearchRequest.AllowedReadPaths`.
7. **Очистка при `ErrCleanupPending`.** Если супервизор не прислал квитанцию `descendants_reaped`, исполнитель не выполняет пост-проверку и не выдаёт результат, но выполняет однократную адресную попытку очистки своих каталогов; вызывающая сторона должна трактовать исход как отказ.
8. **Отложенная очистка при длительном удержании блокировки проекта.** Если конкурирующая операция на том же проекте удерживает блокировку дольше окна ожидания вызывающей стороны, `Run` завершается ошибкой `worktree.ErrResearchCleanupFailed` с пустым `Output`, а удаление временного worktree завершается асинхронно после освобождения блокировки в том же процессе демона. Если процесс демона аварийно завершится (`SIGKILL`/сбой хоста) до освобождения блокировки, временный каталог `.research/<uuid>` может остаться на диске до внешней очистки.
9. **Без автоматических повторов и с отдельной финальной приёмкой 2В.** Ни один исход попытки не запускает платную повторную попытку автоматически. При `unknown` слепой повтор на той же версии заблокирован (`HTTP 409`), а ручной `propose` остаётся доступным. Механика очереди и изоляции 2В проверена автотестами и тестовым адаптером под реальным Landlock. Проверки `scripts/pre-mr` и `revmux` прошли в локальной ветке. Оценка пользы предложения на живом профиле остаётся за владельцем ([план 2В](../plans/completed/20261220-epic-research-queue.md)).
