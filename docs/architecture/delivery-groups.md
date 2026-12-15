# Подготовка одного или нескольких PR по результатам параллельной работы (эпик 8а)

Документ описывает реализованную в Artel v3 общую логику группировки результатов параллельной работы одного проекта в один или несколько PR, локальную изолированную подготовку Git-веток, HTTP API и CLI `artelctl`, правила проверок и прав доступа, восстановление без дублей и способ отдельной локальной проверки на исторических ревизиях А и Б. См. также [обзор архитектуры](README.md), [границы поставки проверенной ревизии (эпик 8)](delivery-boundaries.md) и [руководство по разработке и CLI](../development.md).

## Границы пилота и неизменные ограничения

- **Только локальная подготовка в рабочем режиме.** В [`arteld`](../../cmd/arteld/main.go) сервис [`DeliveryGroupService`](../../internal/app/delivery_groups.go) подключается без внешнего получателя (`target == nil`, `inspector == nil`) и без симуляции проверок (`checkRunner == nil`, `reviewRunner == nil`). Внешняя поставка отключена (`runtime_external_delivery_enabled: false`, `runtime_delivery_scope: "local_verified_git_revision"`). Попытка вызвать внешнюю доставку (`deliver`) или инспекторскую сверку (`reconcile`) в рабочем режиме завершается fail-closed с `HTTP 409 conflict` и нулём внешних вызовов.
- **Никаких поддельных ссылок и клиентских флагов успеха.** Подтверждённые ссылки (`links`) появляются только после реального подтверждения получателем либо явной ручной сверки владельца (`confirm_succeeded`). Маршрут `POST /acp/v1/delivery-groups/{group}/units/{unit}/verify` и команда `artelctl delivery-groups verify` принимают **только** `expected_version` и отклоняют любые переданные клиентом флаги успеха (`HTTP 400`). При отсутствии настроенного доверенного раннера проверок/ревью юнит честно остаётся в `awaiting_verification`.
- **Целевая ветка не изменяется.** Все операции подготовки, слияния/cherry-pick и разрешения конфликтов выполняются во временных detached worktree и публикуются атомарно (`git update-ref --no-deref`) исключительно в прямые ветки `artel/delivery/<group-id>/<unit-key>` с откатом при сбое SQLite и защитой от символических ссылок и подмены сторонних веток ([`internal/worktree/delivery_groups.go`](../../internal/worktree/delivery_groups.go)).
- **Единая модель прав эпика 8 и строгая изоляция грантов.** Политика режимов группировки (`delivery-grouping-policy`) регулирует только форму группировки PR и никогда не выдаёт права на публикацию/PR/слияние/релиз. Права на действия вычисляются динамически как пересечение актуальной политики проекта и сужений **всех** включённых запросов ([`domain.IntersectDeliveryPolicies`](../../internal/domain/delivery_groups.go)). Все маршруты и CLI-команды группировки требуют владельческий токен (`--token-file`); однозапросные гранты координатора и разработчиков (`--agent-file`, `X-Artel-Participant`, `X-Artel-Claim`) отклоняются (`HTTP 401` / код выхода CLI `2`).

## Задание группы, режимы проекта и объяснённое решение в `auto`

- **Явные границы группы.** Группа создаётся только внутри одного проекта и задаётся либо одной явной целью (`selection_kind: "goal"`, обязательный `goal`), либо явным списком запросов (`selection_kind: "request_list"`). Одновременное выполнение запросов само по себе никогда не связывает их по времени. Зависимости между участниками задаются явно (`depends_on`, в CLI — `--dep <REQ_UUID:DEPENDS_ON_UUID>`) с проверкой отсутствия циклов и вычислением детерминированного порядка `merge_order`.
- **Настройки проекта и уточнение в запросе.** Для проекта задаются `default_mode` и непустой набор `allowed_modes` из `single_pr`, `separate_prs`, `auto` (по умолчанию `default_mode: "auto"`, разрешены все три режима). При создании группы `--mode` уточняет режим в пределах `allowed_modes` проекта; попытка выбрать запрещённый проектом режим отклоняется (`HTTP 409`).
- **Режим `auto` с обязательным объяснением.** Группа в `auto` стартует в `decision_state: "awaiting_decision"` (подготовка и поставка заблокированы до решения). Решение записывается через `POST /acp/v1/delivery-groups/{group}/decision` (`artelctl delivery-groups decide`) с владельческим токеном (без расширения агентских грантов), с явным источником `decided_by: "agent"` (и опциональным `agent_label`) либо `decided_by: "owner"`, выбранной стратегией (`single_pr`, `separate_prs` или `partitioned` с явным разбиением на юниты) и обязательным непустым объяснением `explanation`. Решение проверяется против актуальных `allowed_modes` проекта.
- **Частичная готовность и порядок зависимостей.** В `separate_prs` и `partitioned` блокировка запроса Б (`blocked_member`) не задерживает независимый запрос А (`status: "partial_ready"`). Для зависимых юнитов сохраняется строгий топологический `merge_order`: зависимый юнит не может быть поставлен до актуальной готовности и подтверждённой поставки prerequisite-юнита.

## Живое состояние Git и строгие правила проверок

- **Никакого наследования старого ревью.** Ревью отдельного запроса или старой базы никогда не засчитывается как проверка объединённой (`combined`), перебазированной (`rebased`) или конфликт-решённой (`conflict_resolved`) ревизии ([`domain.EvaluateDeliveryUnitVerification`](../../internal/domain/delivery_groups.go)). Доказательства проверок (`delivery_unit_verifications`) привязаны строго к точной паре `(base_revision, assembled_revision)`, а новейший отрицательный результат перекрывает прежнюю готовность до свежего успеха. Зафиксированное требование обязательного `revmux` сохраняется монотонно.
- **Отражение живого Git на чтении.** Маршруты `GET /acp/v1/delivery-groups/{group}` и `GET /acp/v1/delivery-groups/{group}/units/{unit}` (и `artelctl delivery-groups show|unit`) вызывают [`DeliveryGroupService.InspectGroupGit`](../../internal/app/delivery_groups.go) без мутации Git/SQLite. Если целевая ветка (`main`) продвинулась (`base_drifted: true`) или ветка поставки не совпадает с сохранённым `assembled_revision` (`delivery_branch_matches: false`), ответ немедленно понижает `verification.state` до `stale` (`satisfied: false`), переводит `readiness_state` в `base_drifted` или `git_drift` (распространяя ожидание/блокировку на зависимые юниты) и никогда не показывает `status: "ready"` по устаревшей базе.
- **Конфликты и смена базы.** При конфликте объединения `prepare` фиксирует `assembly_state: "conflict"` и не меняет целевую ветку. Приём локально разрешённого коммита (`--resolved-revision`) допускается только для сохранённого конфликта того же состава и неизменившейся базы с проверяемой ancestry-связью со всеми исходными проверенными ревизиями; после записи юнит переходит в `awaiting_verification` до свежих проверок и обязательного ревью.

## Хранилище, идемпотентность и восстановление без дублей

Схема SQLite v20 ([`internal/store/delivery_groups_schema.sql`](../../internal/store/delivery_groups_schema.sql)) добавляет таблицы `project_delivery_group_policies`, `delivery_groups`, `delivery_group_members`, `delivery_units`, `delivery_unit_members`, `delivery_unit_verifications`, `delivery_unit_deliveries` и `delivery_unit_delivery_attempts` рядом со схемой эпика 8.

- До вызова внешнего получателя выполняется проверка живых ссылок Git (`target_branch` + `delivery_branch` под `WithLockedRefs` и блокировкой корня проекта) и актуальных прав под общим `Store.WithDeliveryPolicyLock`, затем фиксируется write-ahead бронь `in_progress` с резервацией `Idempotency-Key` в `mutation_receipts`, и транзакция SQLite закрывается до I/O.
- При потере ответа, таймауте или перезапуске `arteld` (`RecoverACP` -> `RecoverDeliveryUnitDeliveries`) незавершённая запись переходит в `unknown` с пошаговой подсказкой `recovery`. Любой повторный запуск для этого юнита отклоняется (`HTTP 409`, ноль повторных вызовов), а идемпотентный повтор с тем же ключом возвращает сохранённый исход без повторного вызова получателя.
- После сверки (`artelctl delivery-groups resolve` вручную или `reconcile` при наличии read-only инспектора в тестах) уже подтверждённые юниты пропускаются (`already_succeeded`), и продолжение (`deliver`) выполняет только недостающие PR.

## Основные команды CLI и маршруты HTTP

Контракт всех 16 маршрутов зафиксирован в [`api/openapi.yaml`](../../api/openapi.yaml) и реализован в [`internal/api/delivery_groups.go`](../../internal/api/delivery_groups.go) и [`cmd/artelctl/delivery_groups.go`](../../cmd/artelctl/delivery_groups.go). Все команды требуют `--token-file`:

```sh
# 1. Просмотр и настройка режимов группировки проекта (не меняет права поставки эпика 8)
artelctl projects delivery-grouping-policy show --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --project "$PROJECT"
artelctl projects delivery-grouping-policy set --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --project "$PROJECT" --expected-version 0 --default-mode auto --allowed-mode auto --allowed-mode separate_prs

# 2. Создание явной группы (по цели или списку запросов одного проекта; зависимости через --dep)
artelctl delivery-groups create --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --project "$PROJECT" --selection goal --goal "Поставка А и Б" \
  --request "$REQ_A" --request "$REQ_B" --dep "$REQ_B:$REQ_A"

# 3. Запись объяснённого решения агента или владельца для режима auto
artelctl delivery-groups decide --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --group "$GROUP" --expected-version 1 \
  --decided-by agent --agent-label coordinator \
  --strategy separate_prs --explanation "Независимо проверяемые изменения; Б зависит от А и идёт вторым"

# 4. Локальная изолированная подготовка веток artel/delivery/<group-id>/<unit-key>
artelctl delivery-groups prepare --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --group "$GROUP"

# 5. Просмотр состава, порядка, SHA, проверок, живого состояния Git и подтверждённых ссылок
artelctl delivery-groups list --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --project "$PROJECT"
artelctl delivery-groups show --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --group "$GROUP" --format text
artelctl delivery-groups git --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --group "$GROUP"
artelctl delivery-groups unit --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --group "$GROUP" --unit "$UNIT"

# 6. Повторная подготовка одного юнита после локального разрешения конфликта (остаётся в awaiting_verification)
artelctl delivery-groups prepare --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --group "$GROUP" --unit "$UNIT" --expected-version "$VER" --resolved-revision "$RESOLVED_SHA"

# 7. Доверенная проверка (без клиентских флагов успеха; в рабочем режиме без раннера возвращает HTTP 409)
artelctl delivery-groups verify --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --group "$GROUP" --unit "$UNIT" --expected-version "$VER"

# 8. Просмотр и ручная сверка неопределённого исхода поставки (если такой был зафиксирован)
artelctl delivery-groups delivery --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --group "$GROUP" --unit "$UNIT" --delivery "$DELIVERY"
artelctl delivery-groups resolve --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --group "$GROUP" --unit "$UNIT" --delivery "$DELIVERY" --expected-version "$VER" \
  --resolution confirm_succeeded --external-ref "<confirmed-ref>" --reason "Подтверждено на получателе"
```

## Автотесты и отдельная локальная проверка ревизий А и Б

- **Штатные автотесты (CI, без зависимости от истории git и внешних сервисов):** все сценарии приёмки из плана (один общий PR, раздельные независимые PR, заблокированный Б, порядок зависимостей, конфликт и смена базы, запрет публикации и сужение прав, потеря ответа и рестарт без дубля, изоляция грантов, живой дрейф Git, OpenAPI-контракт, CLI и рестарт `arteld`) проверяются на временных Git-репозиториях и тестовом получателе (только в `*_test.go`):
  - [`internal/domain/delivery_groups_test.go`](../../internal/domain/delivery_groups_test.go)
  - [`internal/store/delivery_groups_test.go`](../../internal/store/delivery_groups_test.go)
  - [`internal/worktree/delivery_groups_test.go`](../../internal/worktree/delivery_groups_test.go)
  - [`internal/app/delivery_groups_test.go`](../../internal/app/delivery_groups_test.go)
  - [`internal/api/delivery_groups_test.go`](../../internal/api/delivery_groups_test.go)
  - [`cmd/artelctl/delivery_groups_test.go`](../../cmd/artelctl/delivery_groups_test.go)
  - [`cmd/arteld/main_test.go`](../../cmd/arteld/main_test.go)
- **Отдельная opt-in локальная проверка на исторических ревизиях А (`0d4031e`) и Б (`8a36b01`) от общей базы `5223d0b`** (из [отчёта параллельного пилота](../plans/completed/20261215-parallel-feedback-recovery.md)): в обычном `go test` этот тест пропускается (`t.Skip`), чтобы CI не зависел от истории репозитория. Для отдельной локальной проверки в изолированной временной копии без изменения текущего репозитория и ветки `main`:
  ```sh
  ARTEL_PILOT_AB_SOURCE_REPO=. go test -v ./internal/app -run TestDeliveryGroupLocalPilotABScenario -count=1
  ```
