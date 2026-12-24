# Безопасный исследовательский ход через общий ACP (`native` executor)

Документ описывает внутренний контракт вызова, модель доверия к штатной песочнице адаптера, надзор за процессами на Linux, порядок проверки результата, политику очистки временного worktree и остаточные ограничения сохранённого исследовательского исполнителя (`internal/app/research.go`, `internal/app/research_policy.go`, `internal/acp/research*`, `internal/worktree/research.go`).

> **Статус после перехода к Request-first (схема v35).** Очередь исследования эпиков (`internal/app/epic_research_queue.go`, `epic_research_attempts`, `background_operations.kind='epic_research'`, прежний маршрут целей эпика) удалена вместе с сущностями эпиков ([план Request-first](../plans/completed/20261224-request-first.md)). Сам native research-исполнитель (`app.ResearchExecutor`) и валидация профилей `research` / `research_profiles` сохранены в ядре, но **не вызываются автоматически при создании или выполнении обычных запросов**.

Связанные документы — [действующая архитектура](README.md), [целевая архитектура](target.md), [план Request-first](../plans/completed/20261224-request-first.md), а также исторические планы [2А–2Б](../plans/completed/20261218-local-epic.md) и [2В](../plans/completed/20261220-epic-research-queue.md).

## Назначение и граница ответственности

Исполнитель `app.ResearchExecutor` выполняет ровно один исследовательский ход чтения в изолированной временной копии Git на закреплённом полном SHA через общий протокол ACP v1.

- **Исполнитель исследования (`internal/app/research.go`, `research_policy.go`).** Готовит временный detached worktree без рабочей ветки и без исполнения внешних Git-фильтров. Работает исключительно в штатной песочнице отдельно доверенного адаптера (`native`) с выделенным приватным `HOME`, проверкой `sandbox_option` до промпта и надзором за процессами на Linux. Запускает новую сессию ACP с инструкцией режима чтения (`ARTEL_ACP_MODE=read_only`), подтверждает остановку всего дерева процессов, выполняет независимую пост-проверку Git и адресно удаляет только собственные временные каталоги.
- **Очередь фоновых операций (`background_operations`) без диспетчера эпиков.** Таблица `background_operations` (`internal/domain/background_operations.go`, `internal/store/background_operations.go`) и общий учёт слотов проекта/корня сохранены в хранилище для будущих фоновых операций, но обработчик `epic_research` удалён. Любая база с записями в `epic_research_attempts` или `background_operations.kind='epic_research'` отклоняется fail-closed шлюзом v34 → v35 (`ErrIncompatibleLegacyEpicData`).
- **Обычная разработка не меняется.** `acp.Run`, карточки `RequestCard`, `revmux` и `DeliveryGroup` не зависят от проверок исследования. Обычные запросы (`artelctl requests create`) **никогда** не запускают исследование автоматически.

## Точка интеграции в ядре

Вызывающий код ядра использует `(*app.ResearchExecutor).Run(ctx, app.ResearchRequest)` (`internal/app/research.go`) и проверку политики (`internal/app/research_policy.go`). `ForbiddenRoots` защищает размещение рабочих копий. `PrivateReadDeniedPaths` используется при проверке границ путей (отклоняя пересечение с данными демона и чужими `HOME`). Общие установленные бинарники, такие как `agy`, можно переиспользовать в разных профилях. Доступ команд модели ограничивает доверенный адаптер.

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
    Mode:                  acp.ResearchNative,
    SandboxOption:         projectACP.Research.SandboxOption,
    Profile:               *projectACP.Research.Profile,
    Prompt:                researchTaskPrompt,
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
| `Mode` | Режим исследования, поддерживается только `native` |
| `SandboxOption` | Обязательная именованная опция штатной песочницы для `native` |
| `Profile` | Валидный выделенный профиль исследования ACP (`Command`, `Home`, `Model`, опциональные `Level`/`Options`); поддержка конкретного CLI не зашивается в ядро |
| `Prompt` | Непустая UTF-8 инструкция задачи; исполнитель добавляет обязательный префикс режима чтения с `PinnedSHA` |
| `Timeout` | Положительный таймаут (по умолчанию `300s`, предел `3600s`), ограничивающий `turnCtx` поверх родительского `ctx` |
| `MaxOutputBytes` | Предел собираемого текста `agent_message_chunk` (по умолчанию `256 KiB`, предел `1 MiB`) |
| `BeforePrompt` | Опциональный синхронный колбэк `func(ctx context.Context, sessionID string, info acp.SessionInfo) error`, вызываемый с ограниченным `turnCtx` после `session/new` и подтверждения параметров профиля и `SandboxOption`, строго до отправки `session/prompt`. Возврат ненулевой ошибки или истечение `turnCtx` прерывает ход до промпта, запускает reaping и очистку |

### Выходной контракт (`app.ResearchOutcome`), таймауты и отмена

`ResearchExecutor.Run` возвращает непустой `ResearchOutcome{BaseRevision, RepoCommonDir, Output, Observation}` **только** при выполнении всех условий:

1. Пройден preflight режима `native` (`acp.ProbeResearchMode`) до создания временного worktree и запуска адаптера: подтверждён надзор за потомками на Linux; любой режим кроме `native` отклоняется (`ErrResearchModeUnsupported`).
2. Временный detached worktree создан без небезопасных внешних Git-фильтров и прошёл стартовую сверку.
3. Адаптер завершил свежую сессию ACP (`session/new`, без `session/load`) со `stopReason == "end_turn"` и выдал непустой валидный UTF-8 текст из своей `sessionId` в пределах `MaxOutputBytes` (без битых байт UTF-8 и непарных UTF-16 суррогатов).
4. Супервизор завершился с кодом `0` и явно подтвердил reaping всех потомков (`descendants_reaped == true`) после `Wait4 == ECHILD`. Завершение `session/prompt` со `stopReason == "end_turn"` со стороны адаптера и штатный выход супервизора с кодом `0` после reaping различаются: адаптер может оставаться живым в ожидании stdin до закрытия трубы супервизором, но результат допустим только после обоих подтверждений.
5. `turnCtx` не отменён и его срок не истёк ни после завершения ACP/reaping, ни во время `VerifyClean`, ни после очистки. При истечении `turnCtx` выставляется `Observation.FailureKind = acp.FailureTimeout`, а результат не выдаётся.
6. Независимая пост-проверка `worktree.ResearchWorktree.VerifyClean(turnCtx)` подтвердила сохранность идентичности worktree/`.git`/`AdminGitDir`, отсутствие небезопасных Git-фильтров, отсоединённый `HEAD == PinnedSHA` и пустой `git status --porcelain --untracked-files=all`.
7. Однократная адресная очистка временного detached worktree, его admin-каталога и временных каталогов предпринимается на каждом исходе и должна завершиться без ошибок в пределах окна ожидания вызывающей стороны (`15s` на захват per-project блокировки Git). Бюджет ожидания вызывающей стороны отделён от жизненного цикла самой очистки: если per-project блокировка (внутренняя или переданная через `LockProject`) удерживается конкурирующей операцией дольше бюджета ожидания, удаление может быть отложено асинхронно, а `Run` возвращает `worktree.ErrResearchCleanupFailed` и не выдаёт результат (`Output == ""`), при этом запущенная горутина очистки сохраняет ответственность, дожидается освобождения блокировки через `context.WithoutCancel` независимо от отмены хода, выполняет `wt.Cleanup` ровно один раз и освобождает блокировку.

При нарушении любого условия возвращается ошибка, а `ResearchOutcome.Output` всегда пуст (`""`).

## Сохранённая общая таблица `background_operations` и шлюз v35

- Таблица `background_operations` (`internal/domain/background_operations.go`, `internal/store/background_operations.go`) и общий учёт слотов проекта и корня (`countProjectActiveTx`, `countWorkspaceActiveTx`, `resolveWorkspaceLimitTx`, `projectActiveSlotsCount`) сохранены в ядре без привязки к удалённым эпикам.
- Диспетчер очереди исследования эпиков (`epic_research_queue.go`) и таблица активных попыток `epic_research_attempts` выведены из эксплуатации. При обновлении до схемы v35 или повторном открытии БД шлюз `migrateLegacyEpicRemoval` (`internal/store/legacy_epic_migrations.go`) отклоняет любые оставшиеся записи в `epic_research_attempts` и `background_operations` с `kind='epic_research'` с ошибкой `ErrIncompatibleLegacyEpicData`.
- Валидация конфигурации `research` / `research_profiles` (`internal/acp/config.go`, `internal/acp/launch.go`, `internal/app/research_policy.go`) и привязки `--research` в `artelctl init` / `projects attach` сохранены для режима `native`, но не запускают исследование автоматически для обычных запросов.

### Типизированные ошибки

- `acp.ErrResearchPolicyUnconfirmed`, `acp.ErrResearchPolicyLost`, `acp.ErrResearchSessionRefused` — отказ подтверждения политики, замеченный сброс или отказ создания native-сессии.
- `acp.ErrResearchModeUnsupported` — запрошен неподдерживаемый режим исследования (отличный от `native`).
- `acp.ErrResearchSupervisionUnavailable` — недоступен интерфейс надзора за дочерними процессами (`/proc/thread-self/children` или `PR_GET_CHILD_SUBREAPER`/`PR_SET_CHILD_SUBREAPER`) в preflight либо при фактическом запуске супервизора (код выхода `126`).
- `acp.ErrCleanupPending` — супервизор не подтвердил reaping всех потомков (аварийный выход, таймаут или отсутствие квитанции `descendants_reaped`). Пост-проверка Git не выполняется, результат не выдаётся.
- `acp.ErrOutputTooLarge` — поток `agent_message_chunk` превысил `MaxOutputBytes`.
- `acp.ErrInvalidResearchOutput` — исходные байты `agent_message_chunk` содержат невалидный UTF-8 или непарный UTF-16 суррогат.
- `worktree.ErrUnsafeGitFilter` — в локальной или подключаемой (`include`/`includeIf`) конфигурации Git заданы внешние фильтры `filter.*.smudge`, `filter.*.clean` или `filter.*.process`.
- `app.ErrResearchVerifyFailed` (оборачивает `worktree.ErrResearchWorktreeDirty`, `worktree.ErrResearchHeadChanged`, `worktree.ErrWorkspaceReplaced`, `worktree.ErrUnsafeGitFilter` и др.) — независимая пост-проверка выявила изменение файлов, индекса, `HEAD`, подмену копии, появление фильтра или ошибку ожидания Git (`exec.ErrWaitDelay`).
- `app.ErrEmptyResearchOutput` — ход завершился `end_turn` без содержательного текста.
- `worktree.ErrResearchCleanupFailed`, `app.ErrResearchRuntimeCleanup` — не удалось безопасно удалить временную копию (включая отложенное удаление при длительной конкуренции за per-project блокировку) или runtime-каталог; результат не выдаётся.

## Жизненный цикл и политика Git-конфигурации

1. **Preflight режима и надзора (`acp.ProbeResearchMode`)** выполняется по одному правилу при проверке привязки (`projects attach` / `init`), до подготовки временной копии, при прямом вызове `acp.RunResearch` и повторно в `BeforePrompt` до отправки запроса модели. Поддерживается только режим `native` (любой другой отклоняется с `ErrResearchModeUnsupported`), для которого проверяется интерфейс надзора за потомками (`PR_GET_CHILD_SUBREAPER` и `/proc/thread-self/children`). Предварительная проверка отсекает недоступную среду раньше, но не гарантирует, что запуск удастся: супервизор при фактическом старте независимо включает `PR_SET_CHILD_SUBREAPER` (выход `126` при отказе).
2. **Подготовка временного detached worktree и политика фильтров (`internal/worktree/research.go`)**:
   - Для всех Git-команд исследовательского контура (проверка фильтров, подготовка, сверка, очистка) используется единое очищенное окружение `researchGitEnv`, удаляющее все унаследованные переменные `GIT_*` (включая `GIT_CONFIG`, чтобы исключить перенаправление `git config`), отключающее системную и глобальную конфигурации (`GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`), а также хуки и fsmonitor (`-c core.hooksPath=/dev/null`, `-c core.fsmonitor=false`). Локальная конфигурация репозитория `.git/config` (и её `include`/`includeIf`) продолжает читаться Git, поэтому перед материализацией файлов действует двухфазная защита от фильтров:
     1. проверка эффективной конфигурации в `ProjectRoot` (`git config --list -z`) на наличие непустых `filter.*.smudge`, `filter.*.clean`, `filter.*.process`;
     2. создание detached worktree без материализации файлов (`git worktree add --no-checkout --detach -- <path> <PinnedSHA>`) в эксклюзивно зарезервированный каталог под `<DataDir>.worktrees/.research/<uuid>`;
     3. немедленная сверка до материализации: неизменность `dev/ino` зарезервированного каталога, фактический `--show-toplevel == <path>`, `--git-common-dir == <RepoCommonDir>`, `--git-dir == <AdminGitDir>` внутри `<RepoCommonDir>/worktrees/` и `gitdir`-backpointer (защита от подмены корня через `extensions.worktreeConfig` / повторяющийся `core.worktree`);
     4. повторная проверка эффективной конфигурации внутри созданного `<path>` (`git -C <path> config --list -z`) для отлова условных `[includeIf "gitdir:..."]`, действующих только в каталоге worktree;
     5. материализация дерева с явной привязкой `--git-dir=<AdminGitDir> --work-tree=<path>` (`git checkout --force --detach <PinnedSHA>`), повторная сверка `dev/ino` каталога, `.git` и `<AdminGitDir>`, запись маркера владения `artel-workspace-id`.
   - Если создание копии прервано до записи `HEAD`, Git может ещё не распознавать её как репозиторий. Очистка проверяет идентичность зарезервированного каталога и читает ссылку `.git` напрямую. Пока ссылки нет, имя каталога помогает найти возможную запись в `worktrees`. Удалять её разрешено только после проверки обратной ссылки `gitdir` на эту копию. При неоднозначности или подмене исполнитель возвращает `ErrResearchCleanupFailed` и сохраняет неподтверждённую запись.
3. **Чистое временное окружение** — под `<DataDir>.worktrees/.research-runtime/<uuid>` создаётся пустой приватный (`0700`) временный каталог `tmp` (`TMPDIR`). В качестве `HOME` адаптер получает отдельный постоянный приватный `Profile.Home` с политикой и авторизацией владельца. Artel очищает только собственный временный runtime. При ошибке создания runtime-каталога используется тот же путь однократной блокируемой очистки worktree (включая отложенное доочищение после освобождения занятого лока проекта), а ошибка очистки объединяется с первичной ошибкой.
4. **Супервизор процесса (`internal/acp/research.go`)** — отдельный вход `arteld-acp-research-supervisor` в `acp.SupervisorEntrypoint()`:
   - включает `PR_SET_CHILD_SUBREAPER` на процесс супервизора (выход `126` при отказе);
   - запускает доверенный адаптер (`os.StartProcess(Setpgid: true)`) под общим надзором и передаёт ему ответственность за штатную песочницу команд;
   - передаёт только минимальное окружение (`HOME`, `TMPDIR`, фиксированный `PATH=/usr/local/bin:/usr/bin:/bin`, `GIT_OPTIONAL_LOCKS=0`, `GIT_TERMINAL_PROMPT=0`, `GIT_NO_LAZY_FETCH=1`, `GIT_NO_REPLACE_OBJECTS=1`, `ARTEL_ACP_MODE=read_only`) и только стандартные дескрипторы (без `ARTEL_OWNER_TOKEN`, `ARTEL_ACP_CLI`, `ARTEL_ACP_ENDPOINT`, `ARTEL_ACP_REQUEST`, `ARTEL_REQUEST_CREDENTIAL_FILE` и файла гранта).
5. **Подтверждённый reaping потомков** — при нормальном выходе, отмене, таймауте или сбое супервизор завершает группу `-adapter.Pid` и адаптер (`SIGKILL`), затем безусловно выполняет `reapDescendants()` до `Wait4 == ECHILD` (включая `setsid`-потомков) и лишь после этого записывает квитанцию `{"descendants_reaped": true}` в служебный канал статуса и завершается с кодом `0`.
6. **Независимая пост-проверка Git (`VerifyClean`)** — запускается только после подтверждённого reaping и с использованием строгого `gitRunResearchRO` (где `exec.ErrWaitDelay` считается ошибкой во всех запросах идентичности, списка worktree, `HEAD` и `status`): проверяет неизменность `dev/ino` worktree/`.git`, маркера `AdminGitDir` и `RepoCommonDir`, отсутствие небезопасных Git-фильтров, строго отсоединённый `HEAD == PinnedSHA` и пустой `git status --porcelain --untracked-files=all`.
7. **Адресная очистка (`Cleanup`)** — выполняется ровно один раз на любом исходе (как после хода, так и при раннем сбое создания runtime-каталога). Приватный корень временного runtime (`.research-runtime/<uuid>`, содержащий `TMPDIR` хода; постоянный `Profile.Home` лежит вне него и не затрагивается) удаляется немедленно без захвата блокировки проекта. Удаление временного detached worktree и его admin-каталога выполняется под per-project блокировкой (внутренней или `LockProject`) через `context.WithoutCancel`: если блокировка занята дольше окна ожидания вызывающей стороны (`15s`), `Run` немедленно отказывает с `worktree.ErrResearchCleanupFailed` и пустым `Output`, но фоновая горутина очистки не отменяется — после освобождения блокировки она однократно выполняет `wt.Cleanup` (с собственным лимитом Git-команд `15s`) и гарантированно освобождает блокировку. Перед `git worktree add` каталог эксклюзивно резервируется (`mkdir 0700`) с фиксацией `dev/ino`, а после `finalize` дополнительно фиксируются `dev/ino` файла `.git` и маркер `AdminGitDir`. И при штатной, и при частичной очистке перед каждым разрушительным шагом (включая повторную сверку после `git worktree remove`) проверяется совпадение `dev/ino`, отсутствие симлинков и `gitdir`-backpointer/маркер; при подмене каталога чужие данные сохраняются, а ошибка очистки объединяется с основной. Глобальный `git worktree prune` никогда не вызывается; пользовательские правки, ветки и чужие worktree сохраняются.

## Требования ОС и границы доверия

### Требования ОС

- **Поддерживаемые платформы:** Linux `amd64` и Linux `arm64`.
- **Надзор за процессами:** `PR_SET_CHILD_SUBREAPER` и `/proc/thread-self/children`.
- При отсутствии надзора `projects attach` с выбранным `--research` и прямой вызов `ResearchExecutor.Run` завершаются fail-closed без запуска адаптера (`ErrResearchSupervisionUnavailable`); обычная разработка не зависит от проверок исследования. Предварительная проверка не заменяет фактическую проверку при старте супервизора и не гарантирует, что запуск удастся, если условия хоста изменились позже.

### Граница доверия native

Владелец явно доверяет установленному адаптеру с отдельным постоянным приватным HOME и указывает именованную опцию песочницы. Процесс ACP работает с обычными правами пользователя демона и сам использует настроенную авторизацию. Artel передаёт минимальную среду и удерживает надзор за процессами. Файловые и сетевые ограничения команд модели обеспечивает доверенный адаптер. При компрометации самого адаптера или его некорректной песочнице Artel не накладывает отдельный песочный барьер ядра Linux поверх процесса адаптера, но продолжает проверять границы путей запуска, отсоединённый worktree, отсутствие изменений Git после хода и подтверждение `sandbox_option` по протоколу ACP. `projects readiness` проверяет обычные роли в их `PATH` (`dirname(artelctl):/usr/local/bin:/usr/bin:/bin`). При подключении проекта с профилем исследования (`artelctl init` / `projects attach`) Artel без запуска адаптера проверяет приватный `HOME`, границы и содержимое файла политики `native` (`app.ValidateNativeResearchPolicyFile`, включая привязку `mainCheckout` для Codex-профилей), а также предварительный `acp.ProbeResearchMode` и описание запуска (`internal/acp/launch.go`). При непосредственном выполнении `ResearchExecutor.Run` (`acp.RunResearch`) файл политики `policy_file` не читается и не валидируется; исполнитель проверяет `HOME`, единое описание запуска (`internal/acp/launch.go`: прямой абсолютный исполняемый файл с аргументами, абсолютный `node` с абсолютным читаемым обычным скриптом — для скрипта, переданного `node`, достаточно права чтения `read`, исполняемым командам, целям за `env`, `CODEX_PATH` и интерпретаторам требуется право исполнения `execute`, а напрямую запускаемым `#!`-скриптам нужны и чтение, и исполнение `read_execute`; `/usr/bin/env` с простыми `NAME=value`, включая `CODEX_PATH` и явный абсолютный `PATH=`, перед однозначной целью без `=`, а также поддерживаемые первые строки `#!/abs/interp` без аргумента `node`, `#!/usr/bin/env node` и `#!/usr/bin/env -S NAME=value CODEX_PATH=/abs/cli node` в пределах Linux `BINPRM_BUF_SIZE` 256 байт только с ASCII-пробелом и табуляцией, без кавычек, подстановок и вложенных `#!`-интерпретаторов) в `researchFixedPATH` без каталога `artelctl`, отклоняя неоднозначные симлинки `env`, вложенные цепочки `env`, флаги GNU `env`, `=` в позиции цели `env`, прямой `#!/abs/node <arg>` (включая `nodejs` и алиасы), не-ASCII пробельные разделители (включая NBSP), прямые и промежуточные magic links (`/proc`, `/dev/fd`), невалидный UTF-8 в канонической цели, фатальные ошибки поиска по `PATH` (например, `ELOOP`), подмены `HOME`/`TMPDIR`/`ARTEL_*`/`GIT_*` и пересечение зависимостей с защищёнными путями, а также подтверждает `sandbox_option` по протоколу ACP. Предварительная проверка не запускает команду и не доказывает готовность модулей Node, авторизации, квот, модели или поддержку ACP v1. Переговоры ACP подтверждают выбранные параметры со слов адаптера. Фактическое применение ограничений проверяется отдельно на используемом профиле.

Клиент читает stdout одним читателем, в том числе пока `BeforePrompt` проверяет Git и фиксирует `running`. После подтверждения назначенных опций обновления конфигурации текущей сессии должны сохранять подтверждённую идентичность режима песочницы. Замеченная потеря политики до допуска к записи отменяет отправку. Замеченная потеря во время хода останавливает процесс и отбрасывает вывод, даже если адаптер успел вернуть часть предложения. Действие этой проверки ограничено сообщениями, которые клиент обработал. Своевременное сообщение о смене политики зависит от адаптера.

## Остаточные ограничения

1. **Надзор за процессами требует Linux** (`PR_SET_CHILD_SUBREAPER` и `/proc/thread-self/children`).
2. **Сетевая и файловая изоляция команд модели зависит от доверенного адаптера.** Реальному ACP-адаптеру при живом запуске требуется доступ к API модели; ограничение команд модели, сети и политик провайдера обеспечиваются штатной песочницей адаптера и проверяются отдельно на используемом профиле.
3. **Репозитории с внешними Git-фильтрами отклоняются.** Локальные или подключаемые через `include`/`includeIf` фильтры `filter.*.smudge`/`.clean`/`.process` отклоняются до checkout (`worktree.ErrUnsafeGitFilter`), чтобы исключить исполнение произвольных команд и раскрытие секретов на этапе материализации.
4. **Очистка при `ErrCleanupPending`.** Если супервизор не прислал квитанцию `descendants_reaped`, исполнитель не выполняет пост-проверку и не выдаёт результат, но выполняет однократную адресную попытку очистки своих каталогов; вызывающая сторона должна трактовать исход как отказ.
5. **Отложенная очистка при длительном удержании блокировки проекта.** Очистка временного worktree предпринимается на каждом исходе, но если конкурирующая операция на том же проекте удерживает per-project блокировку дольше окна ожидания вызывающей стороны (`15s`), `Run` завершается ошибкой `worktree.ErrResearchCleanupFailed` с пустым `Output` (результат не выдаётся), а удаление временного worktree откладывается асинхронно и выполняется после освобождения блокировки в том же процессе демона. Если процесс демона аварийно завершится (`SIGKILL`/сбой хоста) до освобождения блокировки, временный каталог `.research/<uuid>` может остаться на диске до внешней очистки.
6. **Не вызывается автоматически для запросов.** `ResearchExecutor` сохраняется в ядре без автоматического запуска при создании или выполнении обычных `Request`. Фактические ограничения команд модели и сети внутри `native`-песочницы зависят от доверенного адаптера и проверяются отдельно на используемом профиле.
