# Безопасный исследовательский ход через общий ACP (2Б)

Документ описывает внутренний контракт вызова, модель изоляции ОС, порядок проверки результата, границы доверия и остаточные ограничения изолированного исполнителя одного исследовательского хода до утверждения плана эпика.

Связь с архитектурой: [целевая архитектура](target.md), [план локального эпика](../plans/20261218-local-epic.md).

## Назначение и граница ответственности

Исполнитель `app.ResearchExecutor` выполняет ровно один исследовательский ход чтения в изолированной временной копии Git на закреплённом полном SHA через общий протокол ACP v1.

- **Входит в 2Б:** подготовка временного detached worktree без рабочей ветки, изоляция процесса адаптера и всех потомков на уровне ОС до запуска, запуск новой сессии ACP с явной инструкцией режима чтения, подтверждённая остановка всего дерева процессов, независимая пост-проверка Git и адресная очистка только собственных временных каталогов.
- **Не входит в 2Б:** планирование в очереди ACP, схема SQLite, сохранение и версионирование предложений эпика, решения владельца, API/CLI/TUI и изменения обычного пути разработки (`internal/app/acp.go`, `internal/app/workspaces.go`). Эти части подключаются инициатором на этапе стыковки 2А и 2Б.
- **Обычная разработка не меняется:** `acp.Run` и `ACPWorkers` сохраняют прежнее поведение; исследовательский режим никогда не активируется автоматически для обычных карточек.

## Точка интеграции для инициатора

При стыковке 2А и 2Б инициатор вызывает `(*app.ResearchExecutor).Run(ctx, app.ResearchRequest)` из ядра (`internal/app/epic_research.go`):

```go
exec := &app.ResearchExecutor{
    DataDir:        paths.DataDir,
    ForbiddenRoots: app.WorkspaceForbiddenRoots(paths, instance, acpCfg),
    CleanupLock:    cleanupLock,
    LockProject:    workspacesLockFunc, // опционально: общая per-project блокировка Git
}

outcome, err := exec.Run(ctx, app.ResearchRequest{
    ProjectRoot:           project.RootPath,
    ExpectedRepoCommonDir: pinnedRepoCommonDir, // опционально; сверяется при непустом значении
    PinnedSHA:             pinnedCommitSHA,     // полный канонический SHA (40 для sha1, 64 для sha256)
    Profile:               projectACP.Coordinator,
    Prompt:                researchTaskPrompt,
    AllowedReadPaths:      extraAdapterReadPaths, // опционально: пути самого адаптера вне /usr
    Timeout:               time.Duration(acpCfg.TurnTimeoutSeconds) * time.Second,
    MaxOutputBytes:        acp.DefaultResearchMaxOutputBytes,
})
```

### Входной контракт (`app.ResearchRequest`)

| Поле | Требование |
| --- | --- |
| `ProjectRoot` | Канонический абсолютный каталог без симлинков, верхний уровень non-bare Git-репозитория |
| `ExpectedRepoCommonDir` | Если задан, должен совпадать с каноническим `--git-common-dir` репозитория |
| `PinnedSHA` | Полный канонический SHA существующего commit-объекта формата репозитория |
| `Profile` | Валидный профиль ACP (`Command`, `Model`, опциональные `Level`/`Options`); поддержка конкретного CLI не зашивается в ядро |
| `Prompt` | Непустая UTF-8 инструкция задачи; исполнитель добавляет обязательный префикс режима чтения с `PinnedSHA` |
| `AllowedReadPaths` | Опциональные канонические пути только для чтения (например, каталог/скрипт адаптера вне `/usr`), не пересекающиеся с защищёнными и запрещёнными корнями; широкие корни (`/`, `/tmp`, `/var/tmp`, `/home`, `/etc`, `/proc`, `/dev`) отклоняются |
| `Timeout` | Положительный таймаут (по умолчанию `300s`, предел `3600s`), дополнительно ограничиваемый дедлайном `ctx` |
| `MaxOutputBytes` | Предел собираемого текста `agent_message_chunk` (по умолчанию `256 KiB`, предел `1 MiB`) |

### Выходной контракт (`app.ResearchOutcome`)

`ResearchExecutor.Run` возвращает непустой `ResearchOutcome{BaseRevision, RepoCommonDir, Output, Observation}` **только** при выполнении всех условий:

1. Пройден preflight изоляции ОС до создания временного worktree и запуска процесса.
2. Адаптер завершил свежую сессию ACP (`session/new`, без `session/load`) со `stopReason == "end_turn"` и выдал непустой UTF-8 текст из своей `sessionId` в пределах `MaxOutputBytes`.
3. Супервизор явно подтвердил завершение и reaping всех потомков (`descendants_reaped == true`, выход `0`).
4. Независимая пост-проверка `worktree.ResearchWorktree.VerifyClean` подтвердила сохранность идентичности worktree/`.git`/`AdminGitDir`, отсоединённый `HEAD == PinnedSHA` и пустой `git status --porcelain --untracked-files=all`.
5. Очистка временного detached worktree, его admin-каталога и приватных `HOME`/`TMPDIR` завершилась без ошибок.

При нарушении любого условия возвращается ошибка, а `ResearchOutcome.Output` всегда пуст (`""`). Валидацию доменной структуры предложения и сохранение выполняет вызывающая сторона на этапе стыковки.

### Типизированные ошибки

- `acp.ErrIsolationUnavailable` — недоступны требования изоляции ОС (не-Linux, неподдерживаемая архитектура, Landlock ABI < 3, недоступен seccomp-фильтр или отказ применения в супервизоре).
- `acp.ErrCleanupPending` — супервизор не подтвердил reaping всех потомков (аварийный выход, таймаут или отсутствие квитанции `descendants_reaped`). Пост-проверка Git в этом случае не выполняется, результат не выдаётся.
- `acp.ErrOutputTooLarge` — поток `agent_message_chunk` превысил `MaxOutputBytes`.
- `app.ErrResearchVerifyFailed` (оборачивает `worktree.ErrResearchWorktreeDirty`, `worktree.ErrResearchHeadChanged`, `worktree.ErrWorkspaceReplaced` и др.) — независимая пост-проверка выявила изменение файлов, индекса, `HEAD` или подмену копии.
- `app.ErrEmptyResearchOutput` — ход завершился `end_turn` без содержательного текста.
- `worktree.ErrResearchCleanupFailed`, `app.ErrResearchRuntimeCleanup` — не удалось безопасно удалить временную копию или runtime-каталог.

## Жизненный цикл и инварианты

1. **Preflight изоляции ОС (`acp.ProbeResearchIsolation`)** — выполняется до создания временных каталогов и запуска процессов.
2. **Временный detached worktree (`internal/worktree/research.go`)** — создаётся в `<DataDir>.worktrees/.research/<uuid>` командой `git -c core.hooksPath=/dev/null worktree add --detach -- <path> <PinnedSHA>` без создания ветки и без пользовательских хуков/конфигов. Фиксируются `dev/ino` каталога и `.git`, канонический `AdminGitDir` строго внутри `<RepoCommonDir>/worktrees/` и приватный маркер владения `artel-workspace-id`.
3. **Чистое временное окружение** — под `<DataDir>.worktrees/.research-runtime/<uuid>` создаются пустые приватные (`0700`) каталоги `home` и `tmp`. `Profile.Home` не монтируется для записи и закрыт от чтения.
4. **Супервизор и изоляция ОС (`internal/acp/research.go`, `internal/acp/isolation_linux.go`)** — отдельный вход `arteld-acp-research-supervisor` в `acp.SupervisorEntrypoint()`:
   - включает `PR_SET_CHILD_SUBREAPER` на процесс супервизора;
   - в выделенной `runtime.LockOSThread()`-горутине (которая не разблокирует поток) устанавливает `PR_SET_NO_NEW_PRIVS`, применяет строгий Landlock allow-list на чтение и запись, устанавливает seccomp-BPF фильтр и только затем вызывает `os.StartProcess` с `Setpgid: true`; при сбое завершается с кодом `125` без запуска адаптера;
   - передаёт только минимальное окружение (`HOME`, `TMPDIR`, фиксированный `PATH=/usr/local/bin:/usr/bin:/bin`, `GIT_OPTIONAL_LOCKS=0`, `GIT_TERMINAL_PROMPT=0`, `GIT_NO_LAZY_FETCH=1`, `GIT_NO_REPLACE_OBJECTS=1`, `ARTEL_ACP_MODE=read_only`) и только стандартные дескрипторы (без `ARTEL_OWNER_TOKEN`, `ARTEL_ACP_CLI`, `ARTEL_ACP_ENDPOINT`, `ARTEL_ACP_REQUEST`, `ARTEL_REQUEST_CREDENTIAL_FILE` и файла гранта).
5. **Подтверждённый reaping потомков** — при нормальном выходе, отмене, таймауте или сбое супервизор завершает группу `-adapter.Pid` и адаптер (`SIGKILL`), затем безусловно выполняет `reapDescendants()` до `Wait4 == ECHILD` (включая отсоединённых `setsid`-потомков) и лишь после этого записывает квитанцию `{"descendants_reaped": true}` в служебный канал статуса.
6. **Независимая пост-проверка Git (`VerifyClean`)** — запускается только после подтверждённого reaping: проверяет неизменность `dev/ino` worktree/`.git`, маркера `AdminGitDir` и `RepoCommonDir`, строго отсоединённый `HEAD` на `PinnedSHA` (через `worktree list --porcelain -z`, `symbolic-ref -q HEAD` и `rev-parse HEAD^{commit}`) и пустой `git status --porcelain --untracked-files=all` с отключёнными хуками и `core.fsmonitor=false`.
7. **Адресная очистка (`Cleanup`)** — выполняется при любом исходе через `context.WithoutCancel` с ограниченным таймаутом. Перед удалением повторно сверяет `dev/ino` каталога и маркер `AdminGitDir`, отказывается переходить по симлинкам и подменённым каталогам, никогда не запускает глобальный `git worktree prune` и сохраняет пользовательские правки, ветки и чужие worktree.

## Требования ОС и границы доверия

### Требования ОС

- **Поддерживаемые платформы:** Linux `amd64` и Linux `arm64`.
- **Ядро Linux:**
  - включённый LSM **Landlock ABI ≥ 3** (требуется для `LANDLOCK_ACCESS_FS_REFER` и `LANDLOCK_ACCESS_FS_TRUNCATE`; на ABI ≥ 5 дополнительно блокируется `LANDLOCK_ACCESS_FS_IOCTL_DEV`);
  - поддержка **seccomp-BPF** (`SECCOMP_GET_ACTION_AVAIL` для `SECCOMP_RET_ERRNO`);
  - поддержка `PR_SET_CHILD_SUBREAPER` и `/proc/thread-self/children`.
- На других ОС и архитектурах, либо при отключённых Landlock/seccomp, исполнитель всегда отказывает до старта (`ErrIsolationUnavailable`).

### Границы доверия (Landlock + seccomp-BPF)

- **Чтение и выполнение (строгий allow-list, без права записи):**
  - временный detached worktree (`Workspace`) — только файлы закреплённой ревизии;
  - исполняемый файл адаптера (вне репозитория и запрещённых путей) и явно перечисленные `AllowedReadPaths`;
  - минимальный набор системных runtime-путей (`/usr`, `/bin`, `/sbin`, `/lib`, `/lib64`, `/etc/ld.so.*`, `/etc/ssl`, `/etc/ca-certificates`, `/etc/alternatives`, `/etc/resolv.conf`, `/etc/hosts`, `/etc/nsswitch.conf`, `/etc/passwd`, `/etc/group`, `/etc/localtime`, `/etc/timezone`, `/etc/gitconfig`, `/proc/sys`, `/proc/cpuinfo`, `/proc/meminfo`, `/dev/zero`, `/dev/urandom`, `/dev/random`); перед запуском каждый существующий путь и его каноническая цель (`EvalSymlinks`, включая алиасы вроде `/bin -> /usr/bin`) сверяются на отсутствие пересечений с `ProjectRoot`, `RepoCommonDir`, `Workspace`, `HomeDir`, `TempDir` и `DeniedPaths`, при пересечении ход отклоняется до старта (`ErrIsolationUnavailable`).
- **Запись (строгий allow-list):**
  - только приватные каталоги конкретного хода `HOME` и `TMPDIR` (под `.research-runtime/<uuid>`) и файловое правило `READ|WRITE|TRUNCATE` для `/dev/null`.
- **Закрыто и от чтения, и от записи:**
  - общий Git-каталог (`RepoCommonDir`, включая локальный `config` с потенциальными секретами в remote URL / `http.extraHeader`, `HEAD`, `refs/`, `objects/` и метаданные других worktree в `worktrees/<other>`); все проверки Git выполняются исключительно доверенным ядром Artel;
  - исходная рабочая копия проекта (`ProjectRoot`, включая незакоммиченные правки владельца);
  - каталог БД демона (`DataDir`), файл владельческого токена (`TokenFile`), каталог грантов (`GrantDir`), `Profile.Home`, соседние рабочие копии запросов, `/tmp`, `/var/tmp` и домашний каталог пользователя ОС.
- **Защита метаданных и запрет обхода (seccomp-BPF, возврат `EACCES`):**
  - блокируются `chmod`/`fchmod`/`fchmodat`/`fchmodat2`, `chown`/`fchown`/`lchown`/`fchownat`, `utime`/`utimes`/`futimesat`/`utimensat`, `*setxattr*`/`*removexattr*` (закрывая пробел `git status` по произвольным изменениям прав и временных меток);
  - блокируются `io_uring_setup`, `ptrace`, `process_vm_readv`, `process_vm_writev`, `mount`, `umount2`, `pivot_root`, `unshare`, `setns`;
  - чужая архитектура ABI завершается `SECCOMP_RET_KILL_PROCESS`.

## Остаточные ограничения

1. **Только Linux (`amd64`/`arm64`) с Landlock ABI ≥ 3 и seccomp-BPF.** На macOS/Windows и старых ядрах Linux без Landlock v3+ ход намеренно не запускается.
2. **Сетевая изоляция не вводится в 2Б.** Реальному ACP-адаптеру при живом запуске требуется доступ к API модели; ограничение сети и политик провайдера остаются зоной конфигурации адаптера/хоста, а не этого исполнителя.
3. **Seccomp блокирует `chmod`/`utimes`/`chown`/`xattr` на уровне процесса.** Поскольку seccomp-BPF не проверяет пути в памяти без гонок TOCTOU, эти системные вызовы возвращают `EACCES` повсеместно, включая временные `HOME`/`TMPDIR`. Адаптер должен задавать права при создании файлов (`open` с `O_CREAT`), а не менять их постфактум.
4. **Символические ссылки и сторонние адаптеры вне `/usr`.** Если реальный ACP-адаптер установлен вне системных каталогов (например, в пользовательском префиксе), вызывающая сторона должна явно передать его установочный путь (без секретов и не перекрывающий защищённые корни) в `ResearchRequest.AllowedReadPaths`.
5. **Очистка при `ErrCleanupPending`.** Если супервизор был аварийно убит извне и не прислал квитанцию `descendants_reaped`, исполнитель не выполняет пост-проверку и не выдаёт результат, но пытается адресно удалить свои каталоги; при незавершённом процессе-потомке очистка может завершиться с ошибкой, и вызывающая сторона должна трактовать исход как отказ.
6. **Отсутствие прямого доступа адаптера к `RepoCommonDir`.** Из-за запрета на чтение общего Git-каталога (защита секретов в `.git/config` и метаданных других worktree) адаптер работает с файлами закреплённой ревизии в `Workspace`, а команды `git` внутри адаптера, требующие чтения `RepoCommonDir`, получают отказ доступа; проверки Git выполняет доверенное ядро.
7. **Отсутствие привязки к очереди и хранилищу.** Дедупликация запусков, лимиты слотов проекта и разбор/сохранение предложения эпика выполняются инициатором при стыковке 2А и 2Б.
