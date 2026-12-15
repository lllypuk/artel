# Границы поставки проверенной ревизии (эпик 8)

Документ описывает политику границ поставки проверенной ревизии автономного запроса, CLI настройки и диагностики, хранение исходов и процедуру сверки неопределённого исхода в закрытом пилоте. См. также [обзор архитектуры](README.md) и [руководство по разработке и CLI](../development.md).

## Границы пилота и разделение понятий

- **По умолчанию всё заканчивается локально.** Все четыре внешние возможности проекта отключены (`false`). Автономный запрос завершается проверенной локальной Git-ревизией в изолированной ветке `artel/request/<request-id>`.
- **Реальная внешняя поставка в пилоте не включена.** В `arteld` интерфейс [`DeliveryTarget`](../../internal/app/revision_delivery.go) не подключается (`target == nil`, `runtime_external_delivery_enabled: false`, `runtime_delivery_scope: "local_verified_git_revision"`). Тестовый получатель существует только в `*_test.go` для проверки настоящего кода принятия решения, блокировок и восстановления. Группировка PR (эпик 8а) и обратный вызов инициатору (А) находятся вне этого слоя.
- **Правдивость `projects readiness`.** Диагностика [`artelctl projects readiness`](../../internal/app/project_readiness.go) всегда отражает фактически доступную границу локальной поставки (`delivery_boundary.scope: "local_verified_git_revision"`, `disallowed: ["git_push", "remote_pull_request", "publish", "deploy", "network_delivery"]`), даже если владелец заранее задал разрешения в политике проекта.
- **Отдельно от ручной Pi delivery и стадий карточек.** Ручная доставка сообщений в сессию Pi (`artelctl delivery enable|revoke`, `/v1/delivery/*`) и внутренние стадии карточек (`planned .. pull_request, release, done`) не связаны с политикой поставки ревизии и не изменяют её прав.

## Политика проекта и сужение на уровне запроса

Владелец задаёт для проекта четыре **независимых явных** булевых разрешения ([`DeliveryPermissions`](../../internal/domain/delivery_policy.go)):

| Разрешение | Назначение | По умолчанию |
| --- | --- | --- |
| `publish_branch` | Публикация рабочей ветки `artel/request/<request-id>` | `false` |
| `create_pull_request` | Создание PR/MR по проверенной ревизии | `false` |
| `merge_target_branch` | Слияние в целевую ветку | `false` |
| `release` | Выпуск релиза | `false` |

Одно разрешение никогда не включает неявно другое (например, `create_pull_request=true` не даёт права на `publish_branch`, `merge_target_branch` или `release`).

### Правила сужения и защита от расширения прав

1. **Только владелец.** Маршруты настройки и диагностики (`/v1/projects/{id}/delivery-policy`, `/acp/v1/requests/{request}/delivery-policy`, `/acp/v1/requests/{request}/deliveries*`) требуют владельческий токен (`--token-file`). Гранты координатора и разработчиков отклоняются (`HTTP 401`), а флаги CLI не принимают `--agent-file`.
2. **Запрос может только сузить политику проекта.** При установке ограничений запроса (`PUT /acp/v1/requests/{request}/delivery-policy` или опционального `delivery_limit` при `POST /acp/v1/requests`) попытка разрешить действие (`true`), которое сейчас запрещено на проекте (`false`), отклоняется с `HTTP 409 conflict`.
3. **Эффективные права вычисляются динамически.** Перед каждым действием и в диагностике вычисляется пересечение актуальной политики проекта и ограничений запроса:
   `effective(action) = project_current(action) && (request_limit(action) != false)`.
4. **Текст цели, агент и устаревшие разрешения не расширяют права.** Текст `goal` никогда не разбирается для выдачи прав. Если владелец сначала разрешил действие на проекте и запросе, а затем отозвал его на проекте, устаревшее `true` на запросе немедленно обрезается до `false` и явно отображается в диагностическом поле `clamped_by_project`.

## Проверка непосредственно перед вызовом получателя

Настоящий код принятия решения ([`RevisionDeliveryService.Deliver`](../../internal/app/revision_delivery.go)) проверяет условия непосредственно перед обращением к `DeliveryTarget`:

1. **Полномочия владельца:** любой агентский актор отклоняется с `forbidden` (ноль вызовов получателя).
2. **Актуальная политика из SQLite:** проект активен (не в архиве), `effective.Allows(action) == true` по текущим таблицам `project_delivery_policies` и `request_delivery_policies`. При запрете или отзыве — `forbidden`, ноль вызовов получателя.
3. **Привязка к закрытому проверенному результату:** запрос в состоянии `done`, имеет `Result` с валидным SHA `Result.Revision`, переданный `revision` точно равен `Result.Revision`; при `review_required=true` последний раунд `request_reviews` имеет статус `passed` для этого запроса, `base_revision`, `Result.Revision` и версий всех карточек.
4. **Наличие исполнителя:** при `target == nil` (штатный режим закрытого пилота) выполнение завершается fail-closed (`conflict`, ноль вызовов).
5. **Живая проверка Git и удержание блокировок до завершения вызова:** через [`RequestWorkspaces.WithVerifiedDeliveryTarget`](../../internal/app/workspaces.go) под блокировкой корня проекта и блокировкой ссылки `WithLockedTip` проверяется целостность worktree (inode/device/admin marker), совпадение `HEAD` и вершины ветки `artel/request/<id>` строго с `Result.Revision`, строгая принадлежность истории после `base_revision` и достижимость всех принятых карточек. Подмена SHA или несанкционированный коммит/amend после закрытия запроса отклоняются до вызова получателя (ноль вызовов).
6. **Сериализация политик, архивации и write-ahead фиксация без открытой SQLite-транзакции на время I/O:** внутри `WithVerifiedDeliveryTarget` и блокировки политик проекта [`Store.WithDeliveryPolicyLock`](../../internal/store/delivery_policy.go) (сериализующей `SetProjectDeliveryPolicy`, `SetRequestDeliveryPolicy` и архивацию/разархивацию проекта `EditProject` до входа в `Store.Apply`) вызывается [`Store.BeginRevisionDelivery`](../../internal/store/delivery_policy.go). Он в одной немедленной транзакции SQLite заново проверяет идемпотентность, актуальные права, активность проекта, результат, привязку worktree, ревью и отсутствие конкурирующей/неизвестной/завершённой поставки, фиксирует запись `in_progress` вместе с `idempotency_key`, `request_path` и `request_hash` и **закрывает транзакцию SQLite до вызова** `DeliveryTarget.Deliver`. Все три блокировки (корень проекта, Git tip `WithLockedTip`, блокировка политик проекта) удерживаются на всё время вызова получателя и фиксации исхода.

## Как хранится исход поставки

Схема SQLite v19 ([`delivery_policy_schema.sql`](../../internal/store/delivery_policy_schema.sql)) добавляет четыре изолированные таблицы:

- `project_delivery_policies` — текущие 4 разрешения проекта, `version`, `updated_at`.
- `request_delivery_policies` — сужения на уровне запроса (`NULL` — следовать проекту, `0` — запрещено, `1` — разрешено в пределах текущей политики проекта), `version`, `updated_at`.
- `request_deliveries` — долговечный журнал поставок проверенной ревизии (`id`, `request_id`, `project_id`, `idempotency_key`, `request_path`, `request_hash`, `action`, `verified_revision`, `base_revision`, `branch`, `state`, `version`, `attempt_count`, `active_attempt_id`, `project_policy_version`, `request_limit_version`, `external_ref`, `outcome_summary`, `unknown_reason`, `failure_reason`, `resolution`, `resolution_reason`, метки времени).
- `request_delivery_attempts` — журнал попыток для каждой записи поставки (`id`, `delivery_id`, `attempt_number`, `state`, `external_ref`, `failure_reason`, `unknown_reason`, `started_at`, `finished_at`, `resolution`, `resolved_at`).

**Идемпотентность `POST /acp/v1/requests/{request}/deliveries`:** ключ `Idempotency-Key` и идентичность запроса (`request_path`, `request_hash`) сохраняются в `request_deliveries` и одновременно резервируются в общей таблице `mutation_receipts` (`status=0`, привязка к `delivery_id`) атомарно в `BeginRevisionDelivery` до вызова получателя, поэтому посторонние мутации с тем же ключом сразу отклоняются с `HTTP 409`, а идентичный конкурентный повтор во время `in_progress` безопасно получает `HTTP 409`. При завершении (`FinishRevisionDelivery`) или восстановлении после рестарта (`RecoverRevisionDeliveries`) своя резервация в `mutation_receipts` атомарно заменяется итоговой квитанцией (`status=200`) с проверкой принадлежности и фактического обновления строки. Повтор с тем же ключом и телом возвращает сохранённый результат (`succeeded`, `unknown` или `not_applied`, в том числе после рестарта) без нового вызова получателя. Повторное использование ключа с другим телом (даже для другого разрешённого действия) отклоняется с `HTTP 409`. Для новой попытки после `not_applied` требуется новый `Idempotency-Key`.

Состояния записи `request_deliveries`:

- `in_progress` — write-ahead бронь зафиксирована до вызова получателя.
- `succeeded` — получатель подтвердил применение (или владелец подтвердил его при сверке `confirm_succeeded`).
- `unknown` — ответ потерян (`response_lost`), истёк таймаут (`timeout`), операция прервана (`interrupted`), произошла неоднозначная ошибка (`ambiguous_error`) или демон перезапустился во время `in_progress` (`daemon_restart`).
- `not_applied` — доказанный отказ до внешнего изменения либо подтверждение владельца `confirm_not_applied` после сверки.

Частичный уникальный индекс `request_deliveries_active_or_final` по `(request_id, action) WHERE state IN ('in_progress','unknown','succeeded')` на уровне БД исключает параллельный запуск, дубль после успеха и слепой повтор после потери ответа или рестарта.

## Как сверять неопределённость после потери ответа или рестарта

При старте `arteld` функция [`RecoverACP`](../../internal/store/acp.go) вызывает [`RecoverRevisionDeliveries`](../../internal/store/delivery_policy.go), переводя все незавершённые `in_progress` записи и попытки в `unknown` с причиной `daemon_restart` без автоматических повторов. Любой повторный запуск того же `(request_id, action)` при состоянии `unknown` отклоняется с `HTTP 409 conflict` и **нулём вызовов** получателя.

Порядок ручной сверки владельцем (**сверка через `delivery-resolve` допустима только в состоянии `unknown`**; для активной записи `in_progress` нужно дождаться её завершения либо перевода в `unknown` при восстановлении после рестарта демона, не повторяя действие):

1. Просмотреть список поставок запроса и детали конкретной записи (включая `recovery`-подсказку с точными `action`, `verify_branch` и `verify_revision`):
   ```sh
   artelctl requests deliveries --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --request "$REQUEST"
   artelctl requests delivery --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --request "$REQUEST" --delivery "$DELIVERY"
   ```
2. Сверить внешний получатель по указанным `action`, ветке `artel/request/<request-id>` и полному проверенному SHA `verified_revision`.
3. Зафиксировать результат сверки с текущей `--expected-version` и непустым `--reason`:
   - Если действие **фактически применено** для проверенной ревизии:
     ```sh
     artelctl requests delivery-resolve --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
       --request "$REQUEST" --delivery "$DELIVERY" --expected-version "$VER" \
       --resolution confirm_succeeded --external-ref "<ref>" \
       --reason "Подтверждено наличие ветки с точным SHA на получателе"
     ```
     Запись переходит в `succeeded`; повторные вызовы для `(request_id, action)` остаются заблокированы.
   - Если владелец **доказал отсутствие внешнего эффекта**:
     ```sh
     artelctl requests delivery-resolve --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
       --request "$REQUEST" --delivery "$DELIVERY" --expected-version "$VER" \
       --resolution confirm_not_applied \
       --reason "Подтверждено отсутствие ветки/PR на получателе"
     ```
     Запись переходит в `not_applied` с сохранением истории попыток, снимая блокировку индекса. Автоповтор не запускается; при новом осознанном запуске политика и ревизия будут проверены заново с нуля.

## Настройка и диагностика через CLI

Все команды реализованы в [`cmd/artelctl/delivery_policy.go`](../../cmd/artelctl/delivery_policy.go) и используют только владельческий токен `--token-file`:

```sh
# Проверить политику проекта (по умолчанию все четыре поля false)
artelctl projects delivery-policy show --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --project "$PROJECT"

# Разрешить только публикацию ветки и создание PR (слияние и релиз остаются false)
artelctl projects delivery-policy set --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --project "$PROJECT" --expected-version 0 \
  --publish-branch=true --create-pull-request=true

# Сузить права конкретного запроса (отключить создание PR)
artelctl requests delivery-policy set --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --request "$REQUEST" --expected-version 0 \
  --publish-branch=true --create-pull-request=false

# Посмотреть эффективные права запроса и обрезанные устаревшие права (clamped_by_project)
artelctl requests delivery-policy show --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --request "$REQUEST"

# Отозвать право на проекте (эффективные права запроса сузятся немедленно)
artelctl projects delivery-policy set --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --project "$PROJECT" --expected-version 1 \
  --publish-branch=false
```

Контракт HTTP-эндпоинтов описан в [`api/openapi.yaml`](../../api/openapi.yaml) и проверяется [`internal/api/delivery_policy_test.go`](../../internal/api/delivery_policy_test.go).
