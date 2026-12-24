# Убрать эпики из разработки Artel (адаптация под GitLab main)

Адаптированный план от 24 декабря 2026 года. База — актуальный GitLab `main` `1d8d8fe7` (схема v34). Референс первичной реализации на v29: `/tmp/artel-request-first.WS8fDn0d/wt` (только чтение).

## Результат и границы

Владелец задаёт результат одним **Request**. Координатор сам планирует работу и разбивает её на **задачи** (`RequestCard`). Без явного требования согласования разработка начинается автономно. Ни размер работы, ни число карточек не требуют родительской сущности «эпик».

Этот срез **удаляет эпики (входы CLI/API, очередь исследования эпиков, верхний уровень канбана эпиков и ядро эпиков), добавляет fail-closed шлюз v34→v35 и обновляет документацию и `CHANGELOG.md`**. Сохраняем:
- модель одного активного исполнителя на запрос, правила ревью, выборочные консультации, версии плана (`save-plan`), канал запроса, вопросы владельца, ручной режим `domain.Task` и Pi;
- независимые `DeliveryGroup`, `delivery_goal_id` и доверенные проверки `delivery-groups verify`;
- актуальный native research-исполнитель GitLab (`internal/app/research.go`, `research_policy.go`, `internal/acp/research*`, `internal/worktree/research.go`), `project_attach`, `project_acp_bindings`, `artelctl init`, `ResearchDeniedPaths`, таблицу `background_operations` и `nextProjectQueueTurnSQL`;
- живой канбан задач (`/v1/kanban/tasks` и TUI-канбан) без эпиков и без `/v1/kanban/goals`.

Отдельным срезом позже: перенос макетов `docs/webui/`, двухуровневая доска `Request → RequestCard`, необязательное предварительное согласование плана запроса.

## Решение для сохранённых данных (v34 → v35)

По решению владельца при следующем переключении рабочего экземпляра БД будет создана с нуля. Для безопасного отказа при случайном открытии прежней БД оставляем строгий fail-closed шлюз **v34 → v35** внутри транзакции миграций (и на каждом повторном открытии v35) до любого восстановления и планирования:
- сохранить историческую цепочку миграций v26..v34 (`epic_channel_schema.sql`, `epic_goals_schema.sql`, `epic_research_schema.sql`, `migrateReservedV34`);
- останавливать открытие/обновление БД с `ErrIncompatibleLegacyEpicData` при наличии **любой** записи в `epic_goal_requests`, `epic_research_attempts`, `background_operations` с `kind='epic_research'`, любого `epic_work` / `result.epic_goal_version` / `request_plan_versions.record.epic_goal_version`, висячих `approved_goal_*`/`submitted_goal_*` в `acp_assignments`/`acp_turns`/`request_cards`/`request_reviews`, непустых `$.requests` в `epic_goal_versions`/`epic_goal_decisions`, неожиданного объекта `legacy_request_epic_keys` до v35 или повреждённой/подменённой view схемы;
- для чистых и допустимых БД (включая v34 без привязок с прежним `epic_key`) однократно архивировать `(request_id, project_id, epic_key)` в `legacy_request_epic_keys` строгим `INSERT INTO`, поднять `user_version` до **35** и сохранить байт-в-байт повтор прежних квитанций `WorkRequestReceipt`.

## Порядок разработки и проверок

Работать в изолированном ворктри от `/home/sasha/Projects/gitlab.shatrov.tech/home/artel` (`1d8d8fe7`). После каждого изменения кода `make lint test`, перед переходом к следующей задаче `make lint test build` с `golangci-lint 2.16.0`. Итоговая приёмка — `bash scripts/pre-mr 1d8d8fe7` (включает `go mod verify` и полный `make check`) и обязательный цикл `revmux` (`hybrid` → `hybrid-final`). Не трогать рабочий демон и его БД.

### Task 1: Закрыть внешние входы, `/v1/kanban/goals` и инструкции агентам

**Файлы.** `cmd/artelctl/{main,requests,request_plans}.go`, `internal/api/{domain,requests,request_plans,kanban}.go`, `api/openapi.yaml`, `internal/app/{acp,acp_prompt_test}.go`, обработчики и тесты `epic_channel` и `epic_goals` в `cmd/artelctl/` и `internal/api/`, а также синхронные правки ссылок в `docs/`.

- [x] Проверить обычные команды создания, плана, сообщений, ответа и `GET /v1/kanban/tasks`. Добавить отрицательные проверки на границе потребителя: неизвестная команда/флаг CLI не отправляет запрос; удалённые маршруты HTTP (включая `/v1/kanban/goals`), старые поля (`epic_key`, `expected_epic_version`) и старый query-параметр `goal_id` на `/v1/kanban/tasks` явно отклоняются (404/400/401) без создания работы, записи или пробуждения. Защитить `save-plan` и прямые изменения карточек.
- [x] Перед удалением тестов канала вынести общие помощники из `cmd/artelctl/epic_channel_test.go` и `internal/api/epic_channel_test.go` без привязки к эпикам. Сохранить сценарии повторного входа и проверки полномочий в обоих `request_plans_test.go`.
- [x] Удалить `epic-goals`, `epic-channel`, `epic-publish`, `epic-ack`, `--epic-key`, `--expected-epic-version`, маршруты `epic_goals`, `epic_channel` и `GET /v1/kanban/goals`, а также подсказки эпика из ACP-промптов обеих ролей. Не ослаблять проверку неизвестных полей, аутентификацию и полномочия.
- [x] Синхронизировать `api/openapi.yaml` с контрактом этапа 1 (удалить удалённые пути/параметры/входные поля, сохранив поля ответов, которые ядро ещё возвращает до шага 2) и синхронно исправить сломанные ссылки в `docs/` (`test_documentation.py`).
- [x] `go test ./cmd/artelctl ./internal/api ./internal/app` и `make lint test build`.

### Task 2: Удалить исполнение эпиков, очередь исследования эпиков, очистить канбан и добавить fail-closed шлюз v34→v35

**Файлы.** `internal/store/{store,legacy_epic_migrations,legacy_epic_archive_schema.sql,migration_test,requests,request_external_closure,request_plans,acp,acp_schedule,acp_turns,request_reviews,overview,metrics,metrics_load,delivery_groups,delivery_policy,background_operations,kanban}.go`, `internal/app/{acp,acp_runtime,workspaces,project_readiness,research}.go`, `internal/domain/{requests,request_plans,background_operations}.go`, `internal/tui/{kanban*,runner_kanban,model,runner,render,client}.go`, `cmd/arteld/main.go`, `tests/e2e/tui_acceptance.py`, `api/openapi.yaml`.

- [x] Вынести исторические миграции v26/v28/v30 (`epic_channel`, `epic_goals`, `epic_research`) в `internal/store/legacy_epic_migrations.go`, сохранив SQL цепочки v26..v34. Добавить строгий fail-closed шлюз **v34 → v35** (`ErrIncompatibleLegacyEpicData`, проверка на апгрейде и на каждом повторном открытии v35, проверка всех 14 реальных таблиц, запрет предсуществующего `legacy_request_epic_keys` до v35 и строгий `INSERT INTO`, отказ при любых `epic_goal_requests`, `epic_research_attempts`, `background_operations.kind='epic_research'`, `epic_work`, `result.epic_goal_version`, `request_plan_versions.record.epic_goal_version`, висячих `approved_goal_*`/`submitted_goal_*` в `acp_assignments`/`acp_turns`/`request_cards`/`request_reviews`, непустых `$.requests` в `epic_goal_versions`/`epic_goal_decisions` и повреждённого JSON). Вывести `ErrIncompatibleLegacyEpicData` при отказе старта `arteld` до восстановления.
- [x] Покрыть тестами в `internal/store/migration_test.go`, `internal/api/requests_test.go` и `cmd/arteld/storage_test.go`: все fail-closed отказы (включая `epic_research_attempts`, `background_operations.kind='epic_research'`, `acp_turns`, `request_plan_versions`, view-подмены, предсуществующий архив, выпавшую таблицу), обновление чистой/допустимой v34 БД и повторное открытие v35, сохранность архива `legacy_request_epic_keys` после `start`/`close`/`close-external`/reopen, байт-в-байт повтор прежней квитанции с фиксированным SHA-256, а также существующие миграции v25/v27/v28→v29/v30..v34 (обновив буквальные ожидания версии 34→35 и переписав фикстуры v29 без удалённых методов эпиков).
- [x] Удалить рабочие `internal/domain/{epic_channel,epic_goal,epic_proposal}.go`, `internal/store/{epic_channel,epic_goals,epic_history,epic_proposals,epic_research}.go`, `internal/app/epic_research_queue.go`, эпик-диспетчер `background_operations`, `ReconcileUnservicedEpicResearch` и эпик-ветки в `acp.go`, `project_readiness.go`, `acp_schedule.go`, `background_operations.go`, `store.go`, `requests.go`, `request_plans.go`, `request_reviews.go`, `overview.go`, `metrics*.go`, `delivery_*.go`, `workspaces.go`. Сохранить `internal/app/epic_research*.go` → `internal/app/research*.go`, `research_policy.go`, `internal/acp/research*`, `internal/worktree/research*`, `project_attach`, `project_acp_bindings`, `artelctl init`, `ResearchDeniedPaths` и `nextProjectQueueTurnSQL`.
- [x] Очистить `internal/store/kanban.go`, `internal/api/kanban.go` и `internal/tui/{kanban*,runner_kanban,model,runner,render,client}.go` от `/v1/kanban/goals` и всех эпик-полей/причин ожидания, сохранив живой downstream-канбан запросов/карточек (`KanbanTaskItem`), навигацию, активность и файлы; перевести `tests/e2e/tui_acceptance.py` на обычные запросы.
- [x] Удалить оставшиеся действующие поля и типы эпика из `api/openapi.yaml` (сохранив исключение `epic_key` только в `WorkRequestReceipt` и запретив его в `WorkRequest`, не открывая `additionalProperties`).
- [x] `go test ./internal/domain ./internal/store ./internal/app ./internal/api ./internal/tui ./cmd/artelctl ./cmd/arteld ./cmd/arteltui` и `make lint test build`.

### Task 3: Согласовать документацию, планы и `CHANGELOG.md`

**Файлы.** `README.md`, `PRODUCT.md`, `CHANGELOG.md`, `docs/{README,roadmap,development,tui,metrics}.md`, `docs/architecture/{README,target,epic-research,delivery-groups}.md`, `docs/plans/{README,completed/README,20261218-epic-approval,20261218-group-check,20261220-local-epic-delivery}.md`, `skills/artel/SKILL.md`.

- [x] Описать путь `Request → задачи` без эпиков, живой канбан без `/v1/kanban/goals`, сохранённый native research-исполнитель и `artelctl init`/привязки, строгий fail-closed шлюз v34→v35 (и создание чистой БД при следующем обновлении пилота) и границы ручного режима. Сохранить актуальные приоритеты GitLab `docs/roadmap.md` (скорость, канбан, несколько проектов, один демон) и добавить отдельный будущий срез необязательного согласования запроса только в `docs/roadmap.md` (без обещания несуществующего флага CLI).
- [x] Актуализировать планы по фактическому состоянию GitLab: перенести `docs/plans/20261218-epic-approval.md` (исторический/замещён) и `docs/plans/20261218-group-check.md` (действует для `DeliveryGroup`) в `docs/plans/completed/` с записями в индексе; перенести `docs/plans/20261220-local-epic-delivery.md` в `docs/plans/archived/` как замещённый (не завершённый); сохранить уже завершённые планы (включая `docs/plans/completed/20261218-local-epic.md`, исследования и канбан). Обновить все относительные ссылки.
- [x] Добавить запись о пользовательских изменениях и требованиях обновления (v34→v35 fail-closed / чистая БД) в `CHANGELOG.md` под `Unreleased`.
- [x] Проверить ссылки, отсутствие живых инструкций эпика, `python3 -B -m unittest discover -s tests -p 'test_documentation.py'` и `make lint test build`.

### Task 4: Итоговая автоматическая приёмка (`scripts/pre-mr`) и аудит

**Файлы проверки.** `Makefile`, `scripts/pre-mr`, `tests/e2e/acp_acceptance.py`, `tests/e2e/tui_acceptance.py`, `internal/store/migration_test.go`, `api/openapi.yaml`.

- [x] Сопоставить критерии приёмки с `tests/e2e/acp_acceptance.py` и обновлённым `tests/e2e/tui_acceptance.py` без дублирования сценариев и без искусственных вопросов.
- [ ] На итоговой ревизии выполнить `bash scripts/pre-mr 1d8d8fe7` (`go mod verify` + полный `make check`), проверить фактический diff на отсутствие живых упоминаний эпиков и зафиксировать прохождение обязательного `revmux` (`hybrid` → `hybrid-final`).
