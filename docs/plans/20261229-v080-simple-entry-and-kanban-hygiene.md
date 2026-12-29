# План релиза `v0.8.0`: простой вход `artel`, гигиена Канбана (скрытие закрытых старше 7 дней) и ворота вырезки legacy

**Статус:** утверждён владельцем 29 декабря 2026 на базе `main @ 8296caa` (`v0.7.1`, схема SQLite v44).
**Связь с общим планом:** детализирует **Релиз 3 (`v0.8.0`, схема SQLite v45)** из [completed/20261228-simplification-closed-loop.md](completed/20261228-simplification-closed-loop.md).
**Принципы:**
- `arteltui` сохраняет **Канбан задач** как основной экран владельца (не заменять доску тремя плоскими списками).
- `artel` строится поверх существующего HTTP API `arteld` без дублирования бизнес-логики и без ослабления гарантий изоляции worktree, прав разработчика, идемпотентности и запрета скрытой внешней публикации.
- Схема SQLite v45 не удаляет исторические таблицы и не делает `DROP TABLE`; откат несовместимого бинарника — только через резервную копию (`backup/restore`), без downgrade-миграций.

---

## 0. Предусловие (`P0`, до старта реализации `v0.8.0`)

Перед масштабной реализацией `v0.8.0` проводится обязательная живая обкатка уже выпущенного **`v0.7.1`** на ноутбуке владельца (`Leadmes`):
1. Классифицировать 8 внешних технических протоколов Hermes (длительность, права, какие ложатся в `delivery_checks` до 600 с, какие требуют отдельного контракта).
2. Прогнать минимум **1 обычную задачу в `direct`** (`requests create --mode direct` — `pinned_base`, `submit-candidate`, `candidate_check` с `ARTEL_CHECK_REPORT_FILE`, встроенный `revmux`, `0` ходов координатора) и **1 сложную `follow-up`-цепочку в `coordinator`**, где координатор (со своим request-grant через MCP `artel_request_review` или `artelctl requests request-review --review-scope chain`) запускает ревью всей цепочки `root.base..head`.
3. Проверить вживую, достаточно ли `Agy` структурированного `ARTEL_CHECK_REPORT_FILE` для самоисправления без подсказки Hermes.
4. Зафиксировать сопоставимый baseline: counts/ожидания (`wait_ms`) берутся из `stats project|request` (`operations.interventions`), а **активные минуты человека и агента-инициатора** измеряются отдельным хронометражом рядом с ручным прогоном в worktree (отсутствующие замеры явно помечать как «неизвестно», не подменяя их полем `wait_ms`).

---

## 1. Декомпозиция `v0.8.0` по независимым вертикальным срезам

| Срез | Состав | Схема / границы | Проверяемый результат |
| --- | --- | --- | --- |
| **8A1 — Гигиена демона** | `arteld --help` / `-h` / `--version` до `local.Resolve`/SQLite/listen + единый источник версии | Без миграции (`cmd/arteld/main.go`) | `arteld --help` → exit 0 в stdout; неизвестный флаг → exit 2; `arteld --version` совпадает с `artelctl`/`arteltui`/`artel-efficiency`/`artel` |
| **8A2 — Схема v45 (`short_id`, `closed_at`, точные block-resolutions `#583`)** | Таблица `request_numbers`, проекция `work_requests.closed_at`, таблица `request_block_resolutions` для `Flow` (`#583`), owner-only resolve `#N → UUID` | **SQLite v45** (без rebuild `work_requests` и без `DROP TABLE`) | Монотонный глобальный `#N` на обеих точках вставки (`create` и `follow-up`), нормализованный `closed_at` на всех 3 терминальных переходах, закрыт pre-existing баг `#583` в `stats flow` |
| **8A3 — Скрытие закрытых задач старше 7 дней в Канбане и Обзоре** | Серверный фильтр `closed=recent\|all` (по умолчанию в API `all` для совместимости; `arteltui`/`artel` запрашивают `recent`) + тумблер `z`/`я` «7д / все» | До `LIMIT+1` только на terminal tier; история в SQLite не удаляется | Закрытые `>= 168 ч` (`done`, `closed_external`, `rejected`) исчезают с доски/обзора без «пустых страниц», `stats`/`list`/`show`/`follow-up`/`chain`/`merge-train` не затронуты; PTY-тесты `80×8` |
| **8B1 — Единый фасад `cmd/artel` (`artel`, `artel run`, `artel status`)** | Единый бинарник `artel` (без аргументов запускает встроенный TUI через общий внутренний Go entrypoint `internal/tui.Run`, не `exec` по `PATH`), `artel run`, `artel status` | Поверх HTTP API `arteld` + `init_prepare.go` | Первый запуск в новом Git-репо ≤ 5 мин без ручного JSON; повторный `artel run` ≤ 30 с (`expected_head` + replay); `artel` открывает Канбан с `#N` |
| **8B2 — Инспекция и локальное принятие (`artel diff`, `artel accept`, статусы на Канбане)** | Read-only patch-diff `artel diff N`, безопасный `artel accept N` (только вывод точной Git-команды по полному SHA), явное разделение «локально / проверено / поставлено» | Owner-only read-only; `accept` не пишет в checkout и не делает `push`; динамическая поставка не кэшируется вечно в `doneRequestCache` | Проверенный patch `base..result` (и отдельно диапазон ревью цепочки) с лимитом размера и `truncated`; `accept` проверяет чистоту/репо/наличие объектов и предупреждает о предках `follow-up` |
| **8B3 — Действия владельца (`artel rework`, `artel retry`, хоткеи Канбана `d`/`w`/`s`/`a`)** | `artel rework N "…"` (строго `done → follow-up`, для open/blocked без скрытого `POST`), `artel retry N --agent …` (`switch-executor` с явным выбором цели), хоткеи `d`/`w`/`s`/`a` (`w`/`s`/`a` только при `--write`) | Строгие замороженные цели (`request_id`, `version`, `block_event_id`) + `409` без авто-повтора | Ни один write-хоткей не работает без `--write`; гонка `open → done` не подменяет подтверждённое действие созданием `follow-up`; блок `A → B` не снимается чужим действием |
| **Пилот 3B (ворота приёмки)** | 10 повседневных задач в 3 реальных репо + контрольные многокарточные задачи уровня `SD06`/`INS-04` | Измеримые критерии приёмки из [completed/20261228-simplification-closed-loop.md](completed/20261228-simplification-closed-loop.md) | `≥ 8/10` без ремонта инфраструктуры, `0` watcher-скриптов/тех-вопросов/прокси-коммитов/пересозданий проекта, `≤ 5 мин` первый запуск / `≤ 30 с` следующий, хронометраж активных минут и качество лучше ручного worktree |
| **8C — Вырезка legacy (отдельное Go/No-Go после пилота 3B)** | Поэтапное удаление `domain.Task`, `integrations/pi-observer`, ручной доставки `stage 4a`, невостребованных отчётов TUI (и опц. асинхронный `delivery-groups single_pr`) | Только после отдельного решения владельца и явного обновления `AGENTS.md`/контрактов | Не блокирует готовность `8A` + `8B`; старые данные SQLite сохранены |

---

## 2. Детальные контракты ключевых срезов

### 2.1. Срез `8A1` — `arteld --help` / `--version`
- В [`cmd/arteld/main.go`](../../cmd/arteld/main.go) (`parseDaemonOptions`) обрабатывать `--help`/`-h` и `--version` **до** `local.Resolve`, проверки адресов, открытия SQLite и запуска listener:
  - `--help` / `-h` → печатает справку в `stdout`, exit `0`.
  - `--version` → печатает `arteld <version>` из единого внутреннего пакета версии (общего с `artelctl`, `arteltui`, `artel-efficiency`, `artel`), exit `0`.
  - Неизвестные флаги или лишние позиционные аргументы → сообщение в `stderr`, exit `2`.

### 2.2. Срез `8A2` — Схема SQLite v45 (`short_id`, `closed_at`, `#583`)
1. **Глобальный монотонный `short_id` на один `data-dir`:**
   - Почему глобальный: команды `artel diff 42`, `artel status`, `arteltui` используются вне конкретного репозитория и в мультипроектном Канбане; локальная нумерация по проекту сделала бы `42` неоднозначным.
   - Почему не `work_requests.rowid` и не префикс UUID: `work_requests.id` имеет `TEXT PRIMARY KEY`, а `rowid` используется как курсор и не является вечным идентификатором.
   - **Хранение без rebuild `work_requests` и без риска для FK:**
     ```sql
     CREATE TABLE IF NOT EXISTS request_numbers (
       short_id   INTEGER PRIMARY KEY AUTOINCREMENT,
       request_id TEXT NOT NULL UNIQUE REFERENCES work_requests(id)
     );
     ```
   - **Backfill в `migrateV45` (внутри общей транзакции миграции с `PRAGMA user_version=45`):**
     `INSERT OR IGNORE INTO request_numbers(request_id) SELECT id FROM work_requests ORDER BY rowid ASC;` (включая архивные проекты).
   - **Точки присвоения:** строго в той же write-транзакции **до** записи `mutation_receipts` в обоих путях вставки `work_requests`:
     - [`internal/store/requests.go`](../../internal/store/requests.go) (`create`),
     - [`internal/store/continuations.go`](../../internal/store/continuations.go) (`follow-up`).
   - **Инварианты:** `short_id > 0`, неизменен, подтверждённые номера не переиспользуются (пропуски после откатов допустимы); единый источник — `request_numbers` (не дублировать в `work_requests.record` JSON, добавлять проекцией в ответы чтения); старые `mutation_receipts` replay не переписываются (если в исторической квитанции нет `short_id`, клиент получает его через `GET /acp/v1/requests/{id}`).
   - **Резолв номера:** отдельный owner-only read-only endpoint `GET /v1/requests/by-number/{short_id}` (принимает только точное десятичное положительное число, без префиксов и wildcard) → возвращает `{short_id, request_id, project_id, state}`. Все мутации по-прежнему идут по каноническому UUID.

2. **Нормализованная проекция `work_requests.closed_at`:**
   - Добавляется `ALTER TABLE work_requests ADD COLUMN closed_at TEXT NOT NULL DEFAULT ''` (без пересборки таблицы).
   - Формат значения: **фиксированный нормализованный UTC с ровно 9 знаками долей секунды** (`2006-01-02T15:04:05.000000000Z`), чтобы SQL-сравнение `closed_at > ?` было точным до наносекунды (без ошибок лексического сравнения `RFC3339Nano` переменной длины и без округления `julianday`).
   - Backfill в `migrateV45` для существующих записей из:
     - `done` → `result.created_at`,
     - `closed_external` → `external_closure.closed_at`,
     - `rejected` → `plan_approval.rejected_at`,
     - если дата отсутствует или невалидна → `''` (консервативно остаётся видимой).
   - Атомарное обновление `closed_at` в той же транзакции на всех трёх терминальных переходах:
     - [`internal/store/requests.go`](../../internal/store/requests.go) (`close`),
     - [`internal/store/request_external_closure.go`](../../internal/store/request_external_closure.go) (`persistExternalClosure`),
     - [`internal/store/plan_approval.go`](../../internal/store/plan_approval.go) (`reject`).

3. **Закрытие pre-existing бага `#583` (`stats flow` после owner retry / switch-executor):**
   - В v45 добавить таблицу `request_block_resolutions (id TEXT PRIMARY KEY, request_id TEXT NOT NULL REFERENCES work_requests(id), block_event_id TEXT NOT NULL, participant TEXT NOT NULL, resolved_at TEXT NOT NULL, resolved_by TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '', UNIQUE(request_id, block_event_id))`.
   - Записывать в той же транзакции разблокировки точный `block_event_id` для:
     - owner retry `request_tech_ops` (`prev.BlockEventID` в [`internal/store/tech_ops.go`](../../internal/store/tech_ops.go)),
     - owner retry direct-mode `request_reviews` (`origin.EventID` в [`internal/store/request_reviews.go`](../../internal/store/request_reviews.go)),
     - `SwitchRequestExecutor` для каждого фактически разблокированного участника ([`internal/store/executor_switch.go`](../../internal/store/executor_switch.go)).
   - В [`internal/store/metrics_load.go`](../../internal/store/metrics_load.go) присоединять `request_block_resolutions` к `loadedBlockEvent.ResolvedAt` точно так же, как сейчас делается для `request_acceptance_block_resolutions` — без парсинга текста канала `arteld → owner`, без домысливания исторических дат и без двойного счёта `owner_unblocks`.

### 2.3. Срез `8A3` — Скрытие выполненных/закрытых задач старше 7 дней
- **Единица фильтрации:** только **`Request` целиком** (никогда не скрывать отдельную карточку `done` внутри открытого `Request` и никогда не фильтровать по `updated_at` карточки).
- **Правило отсечения (по серверному UTC `asOf`):**
  - Применяется одинаково ко всем трём терминальным исходам (`done`, `closed_external`, `rejected`).
  - Запрос скрывается в режиме `recent`, если `closed_at != ''` и **`closed_at <= asOfUTC - 168h`** (закрыт неделю назад и больше; ровно `168 ч` — уже скрыт; `168 ч − 1 нс` — ещё виден).
  - Если `closed_at == ''` (неизвестная историческая дата) — запрос **остаётся видимым** (fail-open для видимости).
  - **Исключение для активной поставки:** локальный `done`, у которого ещё есть незавершённый элемент в активной очереди `merge-train` или незавершённая доставка `delivery-groups`, остаётся видимым до завершения поставки.
- **Место применения в SQL:**
  - В [`internal/store/kanban.go`](../../internal/store/kanban.go) (`queryKanbanTaskTier`, **строго только `tier == 2`**) и в [`internal/store/overview.go`](../../internal/store/overview.go) (`loadOverviewDoneRequests`) — **строго ДО `LIMIT+1`, курсора и 4 MiB byte budget**, сохраняя прежний порядок `ORDER BY r.rowid DESC`. Благодаря этому 100 старых закрытых задач никогда не создадут «пустую страницу» перед свежими задачами и не сломают счётчики шапки или дерево `Запросы → Карточки`.
- **Обратная совместимость HTTP API:**
  - Опциональный query-параметр `closed=recent|all` на `GET /v1/kanban/tasks` и `GET /v1/overview` (валидируется в [`api/openapi.yaml`](../../api/openapi.yaml), неизвестное значение → `HTTP 400`).
  - Отсутствие параметра сохраняет прежнее поведение `all` (не ломает существующих клиентов и тесты).
  - `arteltui` и `artel` по умолчанию явно передают `closed=recent`, а в интерфейсе виден явный признак активного фильтра («Закрытые: 7 дн.» / «Закрытые: все»).
- **Поведение в `arteltui`:**
  - Read-only тумблер **`z` / `я`** («Закрытые: 7д / все») на доске Канбана и в Обзоре (`all` не снимает постраничных лимитов, `0 POST-запросов`). Подсказка о фильтре и клавише видна даже на пустой доске.
  - Параметр `closed` включается в `Action`, `queryKey`, in-flight dedup и `snapshot_builder` (включая уменьшение страницы при `413`); переключение сбрасывает `After`/`PageCursors`, не смешивает кэши двух режимов и отбрасывает запоздалые ответы прежнего режима.
  - При пересечении порога 7 дней без SSE задача исчезает на ближайшем штатном poll; опустевшая последняя страница переводит на предыдущую; уже открытый экран деталей `ViewRequest` не закрывается, а открытое окно подтверждения `--write` не переназначается на другую строку.
- **Где фильтр НИКОГДА не применяется:** `GET /acp/v1/requests` (`requests list`), `GET /acp/v1/requests/{id}` (`show`), `requests chain`, `requests follow-up`, `GET /v1/requests/by-number/{n}`, `stats project|request|card|flow`, `merge-train`, `inbox`, зависимости карточек и история в SQLite.

### 2.4. Срез `8B` — Простой вход `cmd/artel` и улучшения Канбана
1. **Единый бинарник `cmd/artel` (добавляется в `Makefile` и `scripts/with-test-binaries`):**
   - `artel` без аргументов запускает встроенный Канбан через общий внутренний Go entrypoint (`internal/tui.Run`), разделяемый с `cmd/arteltui` (никакого `exec` чужого бинарника из `PATH`).
   - **`artel run "Текст задачи"`** (из любого Git-репозитория):
     - Проверяет доступность локального `arteld`. Если демон не запущен (подтверждено отсутствие процесса/порта, не `401` и не таймаут) — показывает точную команду с доверенным абсолютным путём бинарника и профилем и предлагает явный локальный старт по **`[Y/n]`** (без systemd/автостарта; **никогда** не запускает второй демон при `401`/таймауте, не ставит пакеты и не меняет профили молча).
     - Определяет корень Git, показывает `HEAD` и передаёт `expected_head` в `POST /acp/v1/requests` (при первом входе использует существующий `init_prepare.go` preview/attach/readiness; live `smoke` — отдельное явное подтверждение `[Y/n]`).
     - Раздельные `Idempotency-Key` для `attach`, `smoke`, `create`; при потере ответа на `create` печатает точный recovery с тем же `key` и прежним `expected_head` (не пересчитывая `HEAD`).
     - По умолчанию `execution_mode: "direct"`; `--team` явно запрашивает `coordinator` (проверяет наличие профиля координатора заранее).
     - После постановки печатает `#42 Задача принята. Можно закрыть терминал.`
   - **`artel status`:** компактная сводка очереди с `#N` (и фильтром текущего репо при запуске внутри Git-проекта, либо `--all`).
   - **`artel diff N`:** owner-only read-only endpoint и CLI-вывод **настоящего unified patch** (`base..result` и отдельно диапазон `chain`-ревью для `follow-up`), полученного в `arteld` из проверенного `repo_common_dir` и объектов Git (работает даже после `projects worktrees` cleanup!), с отключёнными `textconv`/внешними diff-драйверами, строгим лимитом размера, явным `truncated: true`, безопасным экранированием терминальных управляющих символов и скрытием запрещённых путей (при этом честно документируется, что произвольный unified patch не гарантирует отсутствие секретов внутри исходного кода — доступ строго owner-only, без записи содержимого патча в логи демона, со скрытием/пометкой ограниченных и усечённых фрагментов).
   - **`artel accept N`:** strictly read-only — проверяет текущий локальный checkout (совпадение репозитория, чистоту дерева, достижимость объектов `result.revision`, соотношение `HEAD` и `base_revision`) и **только печатает точную Git-команду на полный неизменяемый SHA** (`git merge --ff-only <sha>` / `git merge --no-ff <sha>` / диапазон `<base>..<sha>`), с явным предупреждением для `follow-up`, что слияние `head` принесёт также коммиты предков. При несовпадении репо, грязном дереве или недоступных объектах печатает причину, а не готовую команду. Никогда не меняет checkout и не делает `git push`.
   - **`artel rework N "Комментарий"` и `artel retry N --agent <profile>`:**
     - `done` → `artel rework N "…"` создаёт **`follow-up`** от проверенной `result.revision` (никогда не переоткрывает `done`; для `closed_external`/`rejected` без `result.revision` — отказ).
     - Для активных/заблокированных задач: [`internal/store/requests.go`](../../internal/store/requests.go) не разрешает владельцу `move`, а `requests message` (`owner → participant`) в [`internal/store/acp.go`](../../internal/store/acp.go) **не является нейтральной заметкой** (ставит `directed=1`, снимает текущий `blocked → idle`, сбрасывает backoff и будит платный ход без `expected_block_event_id`). Утверждённый контракт `v0.8.0`: `artel rework` работает **строго для `done → follow-up`**; на `open`/`blocked` `artel rework` **не делает `POST`**, а показывает доступные действия и явное предупреждение о последствиях отправки сообщения.
     - `artel retry N --agent <profile>` — обёртка над `switch-executor`: на многокарточных запросах требует явного `--card` или `--role` (отказ при неоднозначности, чтобы не переключать всех разработчиков случайно) и передаёт `expected_block_event_id` при снятии ACP-блока (не выдавать за универсальный retry ревью или проверок).
2. **Улучшения Канбана (`arteltui` / `artel`):**
   - Короткий номер `#N` вместо UUID на доске и в заголовках деталей.
   - Явное разделение статусов:
     - **Реализовано локально** (`done` с `result.revision`),
     - **Проверено независимо** (только при фактическом прохождении `revmux` и всех обязательных `acceptance_checks` без невыполненных/waived пропусков — `waived` и «проверки не настроены» показываются честно, не как «проверено»),
     - **Поставлено** (только при подтверждённом факте поставки конкретных `(request_id, revision, target_branch)` — например, подтверждённый `merge_train` merge или `flow` delivery этой ревизии, но НЕ сам факт создания PR и НЕ вывод `artel accept`). Статус поставки может измениться **после `done`**, поэтому он **не должен замораживаться** в неизменяемом `doneRequestCache` ([`internal/tui/snapshot_builder.go`](../../internal/tui/snapshot_builder.go)).
   - Клавиши: `d` (read-only diff), `z`/`я` (read-only тумблер закрытых `7д / все`), `w` / `s` / `a` — **строго только при `--write`**, `r` остаётся за глобальным обновлением; в режиме дерева `Запросы → Карточки` на родительской строке запроса не выполнять скрытых карточных мутаций через `PrimaryTask`.

### 2.5. Срез `8C` — Физическая вырезка legacy и опциональный `delivery-groups single_pr` (строго после пилота 3B)
- **Не блокирует готовность `8A`/`8B`** — запускается только по отдельному решению владельца (`Go/No-Go`) после прохождения пилота 10/3.
- Порядок безопасной вырезки (отдельными проверяемыми шагами с предварительным обновлением `AGENTS.md`, `Makefile`, `scripts/e2e` и таблицы выживших тестов):
  1. Скрыть из основного UX/справки (`artel` уже не показывает замороженные контуры).
  2. Удалить невостребованные отчёты/экраны в `arteltui` (сохранив Канбан + Обзор + Входящие + Детали + Поток/статистику по итогам пилота).
  3. Удалить CLI/HTTP-маршруты и `integrations/pi-observer` + ручную доставку `stage 4a`.
  4. Убрать активный код `domain.Task` без `DROP TABLE` в SQLite (исторические таблицы и миграции v1–v44 остаются читаемыми/неразрушающими).
- **Асинхронный `delivery-groups single_pr` `reviewRunner`:** отдельный независимый срез только при подтверждённом спросе пилота (фоновая очередь с durable reservation до запуска `revmux`, проверкой `base + assembled + version`, чистым detached checkout после check, без автоповтора неизвестного платного исхода).

---

## 3. Обязательные проверки, регрессии и гейты качества `v0.8.0`

- **Миграция v45:** fresh DB, populated v44 → v45, откат транзакции при ошибке, повторное открытие, `VACUUM`, архивные проекты, несколько проектов, конкурентные `create`/`follow-up`, replay `create` до чтения Git, отказ pre-v45 бинарника на v45 БД.
- **Фильтр 7 дней:** границы `168h - 1ns` (виден) / ровно `168h` (скрыт) / `168h + 1ns` (скрыт), старый `Request` со свежей сдачей/закрытием (виден), 100 старых закрытых перед свежей закрытой (свежая попадает на 1-ю страницу), карточка `done` внутри открытого родителя (видна), неизвестный `closed_at` (виден), переключение `z`/`я` без `POST` в PTY `80×8` (колонки, дерево, `Esc`, отбрасывание запоздалого GET, неизменность открытого `ViewRequest` и write-modal).
- **Фикс `#583` (`Flow`):** блок `A` → owner retry → новый блок `B` того же участника, исторические окна до/после, второй участник, `switch-executor`, replay; `owner_unblocks` без дублей.
- **`cmd/artel` и TUI:** `arteld --help`/`--version`, `artel run` (first-run с явным `[Y/n]` стартом `arteld` и запретом старта при `401`/таймауте + repeat + `409` при смене `HEAD` + replay), `artel diff N` (включая после cleanup worktree, `truncated`, escape-безопасность), `artel accept N` (чистое/грязное дерево, чужое репо, `follow-up` предупреждение, 0 записей в Git), `artel rework` (отсутствие `POST` на `open`/`blocked`, в т.ч. при гонке `open → done`), `artel retry` (`409` при гонке `open → done`, смена блока `A → B` и смена выбранной карты без снятия `B`, `--write` guard), переход `done → delivered` в TUI без рестарта (не заморожен в `doneRequestCache`).
- **Обязательные гейты (`AGENTS.md`):**
  - после каждой правки кода — `make lint test`;
  - перед завершением каждого среза (`8A1`–`8B3`, `8C`) — `make lint test build` + обновление `CHANGELOG.md` (`Unreleased`), [`api/openapi.yaml`](../../api/openapi.yaml), CLI/TUI документации;
  - финальная приёмка — `revmux` (`01–03 hybrid`, `04–08 hybrid-final`, без `--force`) и единый `bash scripts/pre-mr <main-sha> && bash scripts/gitlab-check` (включающий `make check`) на чистом detached worktree.

---

## 4. Утверждённые решения владельца (29 декабря 2026)

1. **Граница 7 дней (`>= 168 ч`):** применяется одинаково ко всем трём терминальным исходам (`done`, `closed_external`, `rejected`) с read-only тумблером `z`/`я` «7д / все» в `arteltui`; локальный `done` с ещё активной незакрытой поставкой (`merge-train` / `delivery-groups`) остаётся видимым до завершения поставки.
2. **Первый запуск `artel run` при остановленном `arteld`:** показывать доверенную команду запуска и предлагать явный локальный старт по `[Y/n]` (без systemd/автостарта и никогда при `401`/таймауте).
3. **Поведение `artel rework`:** строго `done → follow-up`; на открытой/заблокированной задаче `artel rework` не отправляет `POST`, а показывает доступные действия и предупреждение о последствиях wake-сообщения.
4. **Ворота вырезки legacy (`8C` — вариант А):** сначала выпускаем `v0.8.0` со срезами `8A` + `8B`, прогоняем живой пилот `3B` (~10 задач в 3 репо), и затем отдельным решением Go/No-Go выполняем физическую вырезку legacy (`8C`).
