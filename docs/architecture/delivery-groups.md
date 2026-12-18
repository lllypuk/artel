# Подготовка одного или нескольких PR по результатам параллельной работы (эпик 8а)

Документ описывает реализованную в Artel v3 общую логику группировки результатов параллельной работы одного проекта в один или несколько PR, локальную изолированную подготовку Git-веток, HTTP API и CLI `artelctl`, правила проверок и прав доступа, восстановление без дублей и способ отдельной локальной проверки на исторических ревизиях А и Б. См. также [обзор архитектуры](README.md), [границы поставки проверенной ревизии (эпик 8)](delivery-boundaries.md) и [руководство по разработке и CLI](../development.md).

## Границы пилота и неизменные ограничения

- **Только локальная подготовка и доверенная локальная проверка в рабочем режиме.** В [`arteld`](../../cmd/arteld/main.go) сервис [`DeliveryGroupService`](../../internal/app/delivery_groups.go) подключается без внешнего получателя (`target == nil`, `inspector == nil`) и без автоматического ревью собранной группы (`reviewRunner == nil`). Внешняя поставка отключена (`runtime_external_delivery_enabled: false`, `runtime_delivery_scope: "local_verified_git_revision"`). Если в приватном `--acp-config` хотя бы для одного проекта задан опциональный блок `projects.<project-id>.delivery_checks`, `arteld` подключает [`TrustedDeliveryUnitCheckRunner`](../../internal/app/delivery_unit_checks.go) через `WithDeliveryUnitCheckRunner`; без этой настройки `checkRunner == nil`. В рабочем режиме фактические ответы fail-closed при вызове недоступных операций:
  - `deliver` при запрещённых правах эпика 8 (состояние проекта по умолчанию, либо сужение/отзыв прав) возвращает `HTTP 403 forbidden` с нулём вызовов;
  - `deliver` при разрешённых правах эпика 8 (или при активной/неизвестной поставке), `verify` без настроенного `delivery_checks` для данного проекта (либо без `--acp-config`) и `reconcile` без read-only инспектора возвращают `HTTP 409 conflict` с нулём внешних вызовов и без поддельных ссылок.
- **Именованные короткие проверки собранной ветки (`projects.<project-id>.delivery_checks`).** Владелец задаёт именованные команды с фиксированным списком аргументов вне проверяемого репозитория в приватном файле `--acp-config` (`0600` в каталоге `0700` без симлинков; при включении `--acp-config` сохраняются все текущие требования к профилям `coordinator`/`developer` и `artelctl`, а `arteld` запускает цикл ACP-воркеров для готовых запросов):
  - `default` указывает активное имя проверки в `checks` этого проекта; `timeout_seconds` (один общий лимит на блок) по умолчанию `30`, максимум `60` (оставляет запас внутри HTTP-бюджета `90s` / `WriteDeadline` `95s` и CLI `100s`). Некорректная конфигурация отклоняет старт `arteld`.
  - Команда запускается напрямую без shell по проверенному каноническому пути (с запретом зависимых от процесса magic links `/proc` и `/dev/fd`) через поднадзорный subreaper ([`acp.RunSupervisedCommand`](../../internal/acp/supervisor.go)) в изолированном временном detached worktree с абсолютными приватными `HOME` и `TMPDIR`, фиксированным минимальным `PATH` (`/usr/local/bin:/usr/bin:/bin`) без переменных владельца и `ARTEL_*`. При отсутствии настроенной проверки для `Unit.ProjectID` маршрут `verify` возвращает `HTTP 409` до проверки Git и создания checkout. До и после запуска доверенный `git` проверяет, что `HEAD` отсоединён и совпадает с `AssembledRevision`; исполняемый файл (включая цель симлинка) обязан находиться вне проверяемого репозитория, `git-common-dir`, всех связанных worktree (включая `ProjectRoot`) и временной копии. Сырой `stdout`/`stderr` не сохраняется в `checks_summary`.
  - Обычный код выхода `0` при неизменном `HEAD` сохраняет `checks_passed: true` для точной пары `(base_revision, assembled_revision)`; обычный ненулевой код выхода сохраняет `checks_passed: false` и исключает приёмку (`HTTP 200`). Ошибка конфигурации/неизвестное имя/чужой проект/подмена `HEAD` возвращает `HTTP 409`, ошибка запуска бинарника или сигнал — ошибку без записи успеха (`HTTP 500`), тайм-аут запускает завершение группы потомков и возвращает `HTTP 504` (неизвестный исход, без засчитывания проверки); при отмене клиентом группа потомков также завершается без засчитывания проверки, но HTTP-ответ не гарантирован, а при выходе очистки за пределы ожидания супервизора (`ErrCleanupPending`) или раннем обрыве клиента завершение потомков может продолжаться после ответа. Для идемпотентного повтора уже зафиксированной квитанции без повторного запуска команды требуются исходные `--group`, `--unit`, `--expected-version` и `--request-id` (повтор работает и если настройка проверки для проекта позже снята).
  - **Проверка команды не заменяет итоговую приёмку при обязательном ревью.** Отсутствие `reviewRunner` блокирует готовность юнита (`awaiting_verification`, `verification.satisfied: false`) **только** при `review_required: true` (где `review_passed` остаётся `false` даже после `checks_passed: true`); при `review_required: false` успешная проверка переводит юнит в `ready`.
- **Никаких поддельных ссылок и клиентских флагов успеха.** Подтверждённые ссылки (`links`) появляются только после реального подтверждения получателем либо явной ручной сверки владельца (`confirm_succeeded`). Маршрут `POST /acp/v1/delivery-groups/{group}/units/{unit}/verify` и команда `artelctl delivery-groups verify` принимают **только** `expected_version` и отклоняют любые переданные клиентом флаги успеха (`HTTP 400` / exit `2`). При отсутствии настроенного доверенного раннера проверок/ревью юнит честно остаётся в `awaiting_verification`.
- **Сборка учитывает итог каждого запроса.** Для линейной истории Artel переносит одним коммитом разницу между закреплённой базой запроса и его проверенной ревизией. Так файл, который один участник временно добавил и удалил, сохраняется в общем PR, если его добавил другой участник. Для истории с коммитами слияния Artel объединяет проверенную ревизию целиком. Исходные ветки запросов сохраняются.
- **Целевая ветка не изменяется.** Все операции подготовки, слияния/cherry-pick и разрешения конфликтов выполняются во временных detached worktree и публикуются атомарно (`git update-ref --no-deref`) исключительно в прямые ветки `artel/delivery/<group-id>/<unit-key>` с откатом при сбое SQLite и защитой от символических ссылок и подмены сторонних веток ([`internal/worktree/delivery_groups.go`](../../internal/worktree/delivery_groups.go)).
- **Единая модель прав эпика 8 и строгая изоляция грантов.** Политика режимов группировки (`delivery-grouping-policy`) регулирует только форму группировки PR и никогда не выдаёт права на публикацию/PR/слияние/релиз. Права на действия вычисляются динамически как пересечение актуальной политики проекта и сужений **всех** включённых запросов ([`domain.IntersectDeliveryPolicies`](../../internal/domain/delivery_groups.go)). Все маршруты и CLI-команды группировки требуют владельческий токен (`--token-file` / `ARTEL_TOKEN_FILE`); однозапросные гранты координатора и разработчиков (`--agent-file`, `ARTEL_REQUEST_CREDENTIAL_FILE`, `X-Artel-Participant`, `X-Artel-Claim`) отклоняются (`HTTP 401` / код выхода CLI `2`) без неявного перехода к XDG-токену владельца в агентском окружении.

## Задание группы, режимы проекта и объяснённое решение агента в `auto`

- **Явные границы группы (по общей цели без перечисления UUID или по списку).** Группа создаётся только внутри одного проекта:
  - **По одной явной общей цели (`--selection goal --goal-id <GOAL_ID>` без `--request`):** при постановке запросов владелец привязывает их к общему идентификатору `--delivery-goal-id <GOAL_ID>` (`POST /acp/v1/requests`). При создании группы по `goal_id` хранилище выбирает все запросы **только этого проекта** с точным совпадением `delivery_goal_id` и однократно фиксирует их состав в `delivery_group_members` (последующие запросы с тем же `goal_id` не изменяют созданную группу). Одновременный запуск, сходство текста или случайное совпадение описания `goal` никогда не используются для угадывания состава.
  - **По явному списку (`--selection request_list --request <UUID> ...`):** явный список запросов одного проекта с опциональными зависимостями `--dep <REQ_UUID:DEPENDS_ON_UUID>`, проверкой отсутствия циклов и детерминированным `merge_order`.
- **Настройки проекта и уточнение в запросе.** Для проекта задаются `default_mode` и непустой набор `allowed_modes` из `single_pr`, `separate_prs`, `auto` (по умолчанию `default_mode: "auto"`, разрешены все три режима). При создании группы `--mode` уточняет режим в пределах `allowed_modes` проекта; попытка выбрать запрещённый проектом режим отклоняется (`HTTP 409`).
- **Режим `auto`: изолированный обмен решением агента без выдачи токенов.** Группа в `auto` стартует в `decision_state: "awaiting_decision"` (подготовка и поставка заблокированы до решения):
  1. Владелец выгружает самодостаточный пакет задания без секретов и учётных данных (`GET /acp/v1/delivery-groups/{group}/decision-packet` / `artelctl delivery-groups decision-packet --output <private-path>`), содержащий `group_id`, `group_version`, `grouping_policy` (с версией и `allowed_modes`), актуальные эффективные права `permissions`, `live_target_head`, состав участников, зависимости, изменённые файлы каждого готового участника (`changed_files`), пересечения файлов (`overlapping_files`) для оценки независимости/отката и детерминированный `packet_digest` (SHA-256). При записи через `--output` требуется абсолютный путь к новому файлу в приватном каталоге `0700` без симлинков: существующие файлы и симлинки не перезаписываются, файл публикуется с правами `0600`.
  2. Изолированный агент читает **только** пакет задания (без токена владельца и без расширения однозапросных грантов) и формирует структурированный JSON-ответ (`artel.delivery_group_decision_response.v1`) со стратегией (`single_pr`, `separate_prs` или `partitioned`), обязательным объяснением `explanation`, меткой `agent_label` и привязкой к `group_id`, `group_version`, `grouping_policy_version` и `packet_digest`. Без ответа агента группа остаётся в `awaiting_decision`.
  3. Владелец импортирует ответ (`POST /acp/v1/delivery-groups/{group}/decision/import` / `artelctl delivery-groups decide-import --file response.json`). Сначала выполняется строго read-only поиск квитанции по `Idempotency-Key` (с включением `packet_digest` в отпечаток: точный повтор возвращает прежнюю квитанцию, а тот же ключ с другим `packet_digest` отклоняется с `HTTP 409`). При несовпадении `group_version` запись не выполняется (`HTTP 409`). Перед фиксацией удерживаются блокировка проекта, verify-only блокировка целевой ветки `refs/heads/<target_branch>` и `lockDeliveryPolicy`, а внутри немедленной транзакции SQLite повторно сверяются состав, состояния участников, права, политика и `packet_digest`: продвижение `target_branch`, закрытие участника, смена прав/политики или конкурентное решение делают старый ответ недействительным (`HTTP 409`), не перезаписывая группу.
  4. Для явного решения самого владельца служит `POST /acp/v1/delivery-groups/{group}/decision` (`artelctl delivery-groups decide`, в OpenAPI и обработчике допустим только `decided_by: "owner"` без `agent_label`); подмена `decided_by: "agent"` напрямую в `/decision` отклоняется (`HTTP 400` / exit `2`).
  5. **Защита после начала сборки:** после запуска `prepare` (включая состояние `conflict`), записи проверки или начала поставки повторная замена решения транзакционно отклоняется (`HTTP 409`), сохраняя существующие юниты, ветки, доказательства и возможность продолжать с прежней группой.
- **Частичная готовность и порядок зависимостей.** В `separate_prs` и `partitioned` блокировка запроса Б (`blocked_member`) не задерживает независимый запрос А (`status: "partial_ready"`). Для зависимых юнитов сохраняется строгий топологический `merge_order`: зависимый юнит не может быть поставлен до актуальной готовности и подтверждённой поставки prerequisite-юнита.

## Живое состояние Git и строгие правила проверок

- **Никакого наследования старого ревью.** Ревью отдельного запроса или старой базы никогда не засчитывается как проверка объединённой (`combined`), перебазированной (`rebased`) или конфликт-решённой (`conflict_resolved`) ревизии ([`domain.EvaluateDeliveryUnitVerification`](../../internal/domain/delivery_groups.go)). Доказательства проверок (`delivery_unit_verifications`) привязаны строго к точной паре `(base_revision, assembled_revision)`, а новейший отрицательный результат перекрывает прежнюю готовность до свежего успеха. Зафиксированное требование обязательного `revmux` сохраняется монотонно.
- **Отражение живого Git на чтении и единый снимок.** Маршруты `GET /acp/v1/delivery-groups/{group}` и `GET /acp/v1/delivery-groups/{group}/units/{unit}` (и `artelctl delivery-groups show|unit`), а также обогащение отчётов `prepare`/`deliver`/`reconcile`/`decide-import` инспектируют живой Git под единой блокировкой закреплённого репозитория строго по ссылкам и SHA отображаемого снимка (без смешивания флагов от более нового снимка SQLite при конкурентной пересборке; `ShowGroup`/`ShowUnit` выполняют ограниченную повторную загрузку при одновременной смене версий юнитов). Если целевая ветка (`main`) продвинулась (`base_drifted: true`) или ветка поставки не совпадает с сохранённым `assembled_revision` (`delivery_branch_matches: false`), ответ немедленно понижает `verification.state` до `stale` (`satisfied: false`), переводит `readiness_state` в `base_drifted` или `git_drift` (распространяя ожидание/блокировку на зависимые юниты) и никогда не показывает `status: "ready"` по устаревшей базе.
- **Закрепление исходного репозитория и защита от смешения и подмены.** Группа фиксирует общую внутреннюю привязку к исходному репозиторию (`source_project_root`, `source_repo_common_dir`) по закреплённым запросам (`request_workspaces` и `acp_request_queue` для ещё не начатых) и никогда не раскрывает пути хоста в ответах HTTP/CLI или сообщениях об ошибках:
  - Смена `projects.root_path` с `X` на `Y` не переключает существующую группу на `Y`: чтение (`show`, `unit`, `git`), обогащение отчётов, `decision-packet`/`decide-import`, `prepare`, восстановление намерений ссылок и поставка продолжают работать под блокировкой `X`, оставляя `Y` нетронутым; попытка объединить в одну группу запросы из разных репозиториев `X` и `Y` отклоняется (`HTTP 409`) без путей хоста.
  - Поскольку совпадение одного пути `common-dir` не отличает подмену каталога `X` другим репозиторием на том же месте, перед доверием любым данным Git (`ShowGroup`/`ShowUnit`, обогащение отчётов, `InspectGroupGit`, `BuildDecisionPacket`, `ImportAgentDecision`, `PrepareGroup`/`PrepareUnit`, сверка намерений, `VerifyUnit`, `DeliverUnit`) проверяются канонический путь без симлинков, `source_repo_common_dir`, привязки рабочих пространств и наличие коммитов `base_revision`/`verified_revision` всех готовых участников (`VerifyDeliveryGroupRepoLocked`). При подмене `show`/`unit` и обогащение отчётов безопасно деградируют (`git.healthy: false`, `status: "blocked"`, `readiness_state: "git_drift"`, `verification.state: "stale"`, пустые живые SHA, обезличенная ошибка `project repository identity changed`), а `git`, `decision-packet`, `decide-import`, `prepare`, `verify` и `deliver` возвращают `HTTP 409` (`project repository identity changed`) без мутации подменённого каталога и без очистки `delivery_unit_ref_intents`.
  - Ограничения: для группы, в которой все участники ещё `pending` и не имеют готового рабочего пространства, `source_repo_common_dir` и коммиты участников фиксируются при появлении рабочих пространств/решения/сборки (до этого проверяется валидный несимлинковый Git-корень закреплённого `X`). Кроме того, при откате или отложенном удалении ветки поставки проверяется, не открыта ли ветка в worktree владельца: если открыта, операция останавливается fail-closed (`HTTP 409`) без изменения `HEAD`, индекса, ветки и намерения до освобождения worktree.
- **Конфликты и смена базы.** При конфликте объединения `prepare` фиксирует `assembly_state: "conflict"` и не меняет целевую ветку. Приём локально разрешённого коммита (`--resolved-revision`) допускается только для сохранённого конфликта того же состава и неизменившейся базы с проверяемой ancestry-связью со всеми исходными проверенными ревизиями; после записи юнит переходит в `awaiting_verification` до свежих проверок и обязательного ревью.

## Хранилище, идемпотентность и восстановление без дублей

Схема SQLite v20 ([`internal/store/delivery_groups_schema.sql`](../../internal/store/delivery_groups_schema.sql)) добавляет таблицы `project_delivery_group_policies`, `delivery_groups`, `delivery_group_members`, `delivery_units`, `delivery_unit_members`, `delivery_unit_verifications`, `delivery_unit_deliveries`, `delivery_unit_delivery_attempts` и `delivery_unit_ref_intents` рядом со схемой эпика 8.

- **Журнал намерений ссылок (`delivery_unit_ref_intents`) и контрольные точки `PrepareGroup`/`PrepareUnit`:** до публикации или удаления `artel/delivery/<group-id>/<unit-key>` сохраняется запись намерения ссылки; при сбое или перезапуске сверка намерений выполняется сериализованно под блокировкой проекта без затрагивания `target_branch` и более новых веток. Пакетная подготовка `PrepareGroup` сохраняет промежуточные контрольные точки (возобновляемая квитанция `status=-1`), а `PrepareUnit` при переходе ранее собранного юнита в `conflict` с отложенным удалением прежней ветки атомарно фиксирует возобновляемую квитанцию (`status=-1`), которая при повторе тем же ключом и исходной `expected_version` завершает только принадлежащую этому запросу очистку и возвращает зафиксированный конфликт без повторного увеличения версии.
- **Транзитивная блокировка ссылок и write-ahead поставка:** до вызова внешнего получателя выполняется проверка живых ссылок Git (`target_branch`, `delivery_branch` и все транзитивные ветки prerequisite-юнитов под `WithLockedRefs` и блокировкой корня проекта) и актуальных прав под общим `Store.WithDeliveryPolicyLock`, затем фиксируется write-ahead бронь `in_progress` с резервацией `Idempotency-Key` в `mutation_receipts`, и транзакция SQLite закрывается до I/O. Пакетная поставка `DeliverGroup` также сохраняет квитанцию итогового отчёта или ошибки (`unknown`/`conflict`/`forbidden`) по `Idempotency-Key`.
- **Различие повтора тем же ключом и новой операции:**
  - Повтор с **тем же `Idempotency-Key`** и **теми же маршрутом и телом** (включая `packet_digest` для `/decision/import`, `expected_version` для `PrepareUnit` и `action` для `DeliverGroup`/`DeliverUnit`) безопасно воспроизводит сохранённый исход (включая `succeeded`, `unknown`, `not_applied` или зафиксированную ошибку `DeliverGroup`) либо возобновляет прерванный checkpoint `PrepareGroup`/отложенную очистку `PrepareUnit` без повторного запуска и дублирования PR.
  - Повторное использование **того же `Idempotency-Key`** с другим маршрутом, действием, параметрами или другим `packet_digest` (например, смешение `PrepareGroup` и `DeliverGroup` или подмена `expected_version`) немедленно отклоняется с `HTTP 409 conflict`.
  - Для запуска **новой** операции (например, повторной попытки после сверки `confirm_not_applied`, новой пересборки после смены базы или разрешения конфликта) обязательно требуется **новый `Idempotency-Key`**.
- **Сверка после потери ответа или рестарта:** при потере ответа, таймауте или перезапуске `arteld` (`RecoverACP` -> `RecoverDeliveryUnitDeliveries`) незавершённая запись поставки переходит в `unknown` с пошаговой подсказкой `recovery`. Любой повторный запуск для этого юнита отклоняется (`HTTP 409`, ноль повторных вызовов). После сверки (`artelctl delivery-groups resolve` вручную или `reconcile` при наличии read-only инспектора в тестах) уже подтверждённые юниты пропускаются (`already_succeeded`), и продолжение (`deliver`) выполняет только недостающие PR. При отзыве режима группировки на проекте (`mode_allowed_now: false`) группа переходит в `status: "blocked"` (если не находится в `completed`, `delivering` или `unknown`).

## Основные команды CLI и маршруты HTTP

Контракт всех 18 маршрутов зафиксирован в [`api/openapi.yaml`](../../api/openapi.yaml) и реализован в [`internal/api/delivery_groups.go`](../../internal/api/delivery_groups.go) и [`cmd/artelctl/delivery_groups.go`](../../cmd/artelctl/delivery_groups.go). Все команды требуют владельческий токен (`--token-file` / `ARTEL_TOKEN_FILE`) и отклоняют `ARTEL_REQUEST_CREDENTIAL_FILE`:

```sh
# 1. Просмотр и настройка режимов группировки проекта (не меняет права поставки эпика 8)
artelctl projects delivery-grouping-policy show --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --project "$PROJECT"
artelctl projects delivery-grouping-policy set --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --project "$PROJECT" --expected-version 0 --default-mode auto --allowed-mode auto --allowed-mode separate_prs

# 2а. Постановка запросов с общей явной целью и создание группы по цели БЕЗ перечисления --request UUID
artelctl requests create --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --project "$PROJECT" --goal "Задача А" --delivery-goal-id "goal-ab"
artelctl requests create --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --project "$PROJECT" --goal "Задача Б" --delivery-goal-id "goal-ab"
artelctl delivery-groups create --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --project "$PROJECT" --selection goal --goal-id "goal-ab" --goal "Поставка А и Б"

# 2б. Либо создание группы явным списком запросов одного проекта с зависимостями --dep
artelctl delivery-groups create --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --project "$PROJECT" --selection request_list \
  --request "$REQ_A" --request "$REQ_B" --dep "$REQ_B:$REQ_A"

# 3а. Решение агента в режиме auto: экспорт пакета без секретов в приватный каталог 0700 -> изолированный агент -> импорт ответа
artelctl delivery-groups decision-packet --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --group "$GROUP" --output "$PRIVATE_DIR/decision-packet.json"
# Изолированный агент читает только $PRIVATE_DIR/decision-packet.json и пишет структурированный $PRIVATE_DIR/decision-response.json
artelctl delivery-groups decide-import --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --group "$GROUP" --file "$PRIVATE_DIR/decision-response.json"

# 3б. Либо явное решение владельца для режима auto
artelctl delivery-groups decide --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --group "$GROUP" --expected-version 1 \
  --strategy separate_prs --explanation "Независимо проверяемые изменения; отдельные PR для независимого отката"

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

# 7. Доверенная проверка (без клиентских флагов успеха; запускает projects.<id>.delivery_checks.default из --acp-config, без настройки возвращает HTTP 409)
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
  - [`internal/app/delivery_unit_checks_test.go`](../../internal/app/delivery_unit_checks_test.go)
  - [`internal/app/delivery_groups_revmux_test.go`](../../internal/app/delivery_groups_revmux_test.go)
  - [`internal/api/delivery_groups_test.go`](../../internal/api/delivery_groups_test.go)
  - [`cmd/artelctl/delivery_groups_test.go`](../../cmd/artelctl/delivery_groups_test.go)
  - [`cmd/arteld/main_test.go`](../../cmd/arteld/main_test.go)
  - [`cmd/arteld/delivery_unit_checks_test.go`](../../cmd/arteld/delivery_unit_checks_test.go)
- **Отдельная opt-in локальная проверка на исторических ревизиях А (`0d4031e`) и Б (`8a36b01`) от общей базы `5223d0b`** (из [отчёта параллельного пилота](../plans/completed/20261215-parallel-feedback-recovery.md)): в обычном `go test` этот тест пропускается (`t.Skip`), чтобы CI не зависел от истории репозитория. Для отдельной локальной проверки в изолированной временной копии без изменения текущего репозитория и ветки `main`:
  ```sh
  ARTEL_PILOT_AB_SOURCE_REPO=. go test -v ./internal/app -run TestDeliveryGroupLocalPilotABScenario -count=1
  ```
