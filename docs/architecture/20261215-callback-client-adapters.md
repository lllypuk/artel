# Реестр клиентов обратных вызовов и пробелы Claude Code / agy (эпик 4б)

Документ описывает унифицированное подключение клиентов обратного вызова в ядре Artel v3, единые правила валидации/нормализации адресов диалогов во всех слоях, подтверждённые автоматические проверки на адаптере Codex и втором тестовом адаптере, а также отдельно зафиксированные возможности и пробелы для **Claude Code** и **agy**.

Связанные документы: [Обратный вызов инициатору](20261215-initiator-callback-receiver.md) · [Архитектура Artel v3](README.md) · [Руководство разработчика и CLI](../development.md) · [HTTP API](../../api/openapi.yaml)

## Проблема прежней реализации

В первом варианте получателя (ревизия `d35c34c` / `019a492`) утверждалось, что ядро не зависит от Codex, однако на практике подключение второго клиента блокировалось в четырёх местах:

1. `domain.ValidCallbackClient` допускал только `"codex"`.
2. `domain.NormalizeCallbackConversationID` требовал 36-символьный UUID для любого клиента (включая `ClaimCallback`, `PutCallbackBinding`, `BuildRecoveryGuide` и CLI).
3. `cmd/artelctl/callbacks.go` (`callbacks check` и `callbacks receive`) напрямую требовал `--codex-socket` и конструировал `callbacks.CodexAppServerAdapter`.
4. `api/openapi.yaml` ограничивал `PutCallbackBinding.client` через `enum: [codex]`, а `conversation_id` — схемой `UUID`.

## Единый реестр клиентов и согласованная валидация во всех слоях

Список поддерживаемых клиентов и их нормализаторов задаётся в **одном** источнике без дублирующих списков и без глобального изменяемого состояния:

- **Единый источник клиентских правил ([`internal/domain/callbacks.go`](../../internal/domain/callbacks.go))**: `DefaultCallbackClientRegistry()` — единственный продакшен-перечень `CallbackClientSpec` (`Name` в формате `^[a-z][a-z0-9_-]{0,63}$` и `NormalizeConversationID(raw) (string, bool)`). Сейчас в нём зарегистрирован **только `codex`**.
  - `CallbackClientRegistry.NormalizeConversationID` проверяет универсальные границы безопасности (`ValidCallbackConversationID`: непустая строка до 256 байт, только печатные ASCII без пробелов и управляющих символов `0x21..0x7e`) **до вызова** адаптерного нормализатора, а затем повторно проверяет результат и идемпотентность (`Normalize(norm) == norm`). Поэтому ввод за пределами ASCII (например, `room:K` с `U+212A`, который `strings.ToLower` сводит к `room:k`), пробелы по краям или превышение 256 байт отклоняются одинаково в `bind`, `check`, `claim`, OpenAPI и восстановлении, тогда как допустимый ASCII верхнего регистра (например, `ROOM:Alpha-42` или UUID Codex в верхнем регистре) нормализуется одинаково во всех слоях.
  - Внутренние идентификаторы Artel (`request_id`, `project_id`, `binding_id`, `callback_id`, `attempt_id`, `decision_id`, `review_id`, `event_id`, `blocking_callback_id`, `Idempotency-Key`) и адреса диалогов **Codex** (`NormalizeCodexConversationID`) по-прежнему требуют строгий 36-символьный канонический ненулевой UUID.
- **Производный реестр фабрик адаптеров ([`internal/callbacks/registry.go`](../../internal/callbacks/registry.go)) и штатный путь демона ([`cmd/arteld/main.go`](../../cmd/arteld/main.go))**:
  - `callbacks.DefaultRegistry()` не ведёт второй независимый перечень клиентов: `newRegistryForClients` строит его напрямую из `domain.DefaultCallbackClientRegistry()`, удерживая ту же ссылку `*domain.CallbackClientRegistry` (`DefaultRegistry().Clients() == domain.DefaultCallbackClientRegistry()`) и проверяя двустороннюю полноту фабрик (добавление клиента в домене без фабрики или фабрики без доменной регистрации немедленно завершается ошибкой).
  - При старте `arteld` открывает хранилище через `store.OpenWithCallbackClients(..., callbacks.DefaultRegistry().Clients())` до `RecoverACP` / `RecoverCallbacks` и до запуска HTTP-слушателей; `artelctl` использует тот же `callbacks.DefaultRegistry()`.
  - `AdapterConfig` принимает только явно разрешённые неисполняемые локальные параметры подключения (`CodexSocket` только для `codex` с проверкой отсутствия симлинков и управляющих символов; `Timeout`). Произвольные исполняемые команды, shell-строки, пути к секретам и переопределение прав через параметры запрещены.
  - `BuildAdapter` дополнительно проверяет совпадение `adapter.Client() == client`, исключая ошибочную маршрутизацию другого клиента в Codex.

Одни и те же правила клиента и адреса применяются согласованно во всех пяти слоях:

| Слой | Как применяются правила реестра |
| --- | --- |
| **CLI (`cmd/artelctl/callbacks.go`)** | `callbacks bind`, `check` и `receive` проверяют `reg.Supports(client)`, нормализуют `--conversation` через `reg.NormalizeConversationID`, строят адаптер только через `reg.BuildAdapter` (без прямого `CodexAppServerAdapter`) и при `check --request` сверяют соответствие клиента активной привязки. `callbacks show` и `details` строят `RecoveryGuide` через `reg.Clients()`. |
| **HTTP API и OpenAPI (`internal/api/request_callbacks.go`, `api/openapi.yaml`)** | Схемы `CallbackClient` (`^[a-z][a-z0-9_-]*$`, до 64 байт) и `CallbackConversationID` (`^[!-~]+$`, `1..256` байт) снимают жёсткую привязку к `codex` и UUID для внешних адресов, сохраняя строгий `UUID` для всех идентификаторов Artel. Маршруты делегируют проверку активному реестру `Store` и сохраняют строго владельческую авторизацию (`401` для агентов ACP, `observer`, `delivery`, `block-reactions`). |
| **Хранилище (`internal/store/request_callbacks.go`, `requests.go`, `acp.go`, `request_reviews.go`)** | `Store.CallbackClients()` используется при `PutCallbackBinding`, материализации событий (`decision_requested`, `work_blocked`, `request_completed` и поздней привязке), `ClaimCallback` (с нормализацией адреса по клиенту колбэка до вычисления ключа идемпотентности), `RecordCallbackAttempt`, `AckCallbackProcessing`, `ConfirmCallbackReply` и `ResolveCallback`. Глобальная сериализация и уникальный индекс `request_callbacks_one_conversation_reservation` действуют по паре `(client, conversation_id)`, изолируя одинаковые адреса разных клиентов; смена `client` при неизменном `conversation_id` фиксируется как `binding_changed`. |
| **Получатель (`internal/callbacks/receiver.go`)** | `NewReceiver` проверяет адаптер по `ReceiverOptions.Clients`, `verifyStartupBindingAndClient`, `prepareCallbackPayload` и `verifyPreExecFreshness` проверяют каноничность `(client, conversation_id)` по тому же реестру, сохраняя общую очередь, дедупликацию SSE, долговременные попытки, `0600`-курсор и обязательный `PreSendGuard` перед необратимой отправкой. |
| **Восстановление (`internal/callbacks/recovery.go`, `internal/store/request_callbacks.go`)** | `RecoverCallbacks` переводит любые незавершённые `dispatching`-попытки всех клиентов в `unknown` (`daemon_restart`) без автоповтора. `ResolveCallback` сверяет клиент и канонический адрес перед возвратом в `pending` или переводом в `accepted`. `BuildRecoveryGuideWithRegistry` и `BuildConversationBlockedRecoveryWithRegistry` формируют подсказки восстановления для валидных адресов любого зарегистрированного клиента (в том числе не-UUID). |

## Что проверено автоматически (без живых клиентов)

В боевом реестре включён **только `codex`**. Второй адаптер с не-UUID форматом адреса (`testchat`, формат `room:<slug>` с нормализацией регистра) и адаптер с общим адресом (`altclient`) подключаются **исключительно в тестах**:

- **Домен (`internal/domain/callbacks_test.go`)**: продакшен-реестр содержит только `codex` (отвергает `claude`, `agy`, `agterm`); строгий UUID для `codex`; проверка универсальных границ `raw` **до вызова** нормализатора (отклонение `room:K` / `U+212A`, пробелов и >256 байт даже при маскирующем нормализаторе; допустимый ASCII верхнего регистра `ROOM:Alpha-42` -> `room:alpha-42`), отклонение небезопасного результата и неидемпотентности без мутации продакшен-реестра.
- **Хранилище и демон (`internal/store/request_callbacks_test.go`, `cmd/arteld/storage_test.go`)**: полный цикл на не-UUID адресе `room:alpha-42` (привязка, материализация, claim с нормализацией и идемпотентным повтором, отклонение `room:K` и в `PutCallbackBinding`, и в `ClaimCallback`, `accepted -> ack -> confirm-reply`, тайминги), изоляция одинакового адреса у `codex` и `altclient` при активном `dispatching` и после `RecoverCallbacks` (`daemon_restart`), смена клиента на том же адресе (`binding_changed`), отказ в материализации/claim после отката к продакшен-реестру, а также проверка штатного старта `arteld` через `store.OpenWithCallbackClients(..., callbacks.DefaultRegistry().Clients())`.
- **HTTP API и OpenAPI (`internal/api/request_callbacks_test.go`)**: проверка полного HTTP-цикла не-UUID клиента валидатором `kin-openapi` против `api/openapi.yaml`, строгие UUID на идентификаторах Artel и Codex, отказ `claude`/`agy`/`agterm` в продакшен-реестре (`400`) и сохранённые границы владельческой авторизации (`401`).
- **Реестр, получатель и имитация Codex App Server (`internal/callbacks/registry_test.go`, `codex_test.go`, `receiver_test.go`, `tests/e2e/callbacks_acceptance.py`)**:
  - одновременная приёмка реального `CodexAppServerAdapter` (по локальному фейковому Unix WebSocket App Server) и тестовых адаптеров через один `Registry`;
  - изоляция одинаковых адресов разных клиентов (`codex` удерживает `dispatching`, пока `altclient` свободно доставляет на тот же адрес);
  - занятая сессия (`session_busy`) -> отложенная доставка без прерывания;
  - разрыв/переподключение (`client_unavailable` + перезапуск получателя с сохранённым курсором) без дублирования ответа;
  - остановка на неизвестном исходе (`transport_disconnected`, `daemon_restart`) с непустым `RecoveryGuide` для не-UUID адреса `room:beta-99` и прерывание внешней отправки через обязательный `PreSendGuard` до запуска.
- **CLI (`cmd/artelctl/callbacks_test.go`)**: продакшен-CLI отклоняет `claude`, `agy`, `agterm` (`bind`/`receive` -> код `2`, `check` -> код `3` с `unsupported_client`); с тестовым реестром `callbacks check`, `bind`, `receive`, `show`, `details` маршрутизируют не-UUID клиент в его адаптер без `--codex-socket`, отклоняют `--codex-socket` для не-Codex клиентов (код `2`), отвергают несовпадение клиента при `check --request` (код `3`) и возвращают `RecoveryGuide` для не-UUID адреса.

Никакой имитации ввода в терминал, запусков живых клиентов или обращений к реальным данным и учётным записям не выполняется.

## Возможности и пробелы: Claude Code и agy

> [!IMPORTANT]
> На текущий момент **ни Claude Code, ни agy не поддерживаются как клиенты обратных вызовов** и **не включены** в продакшен-реестр (`DefaultCallbackClientRegistry` / `DefaultRegistry`). Запуск этих агентов как исполнителей через ACP (`internal/acp`) не обеспечивает контракт обратного вызова в исходный диалог инициатора.

### Зафиксированные факты разведки инициатора (обновлено 27 декабря 2026, без запуска живых клиентов)

| Клиент | Версия локальной справки | Известные интерфейсы и флаги | Официальная документация |
| --- | --- | --- | --- |
| **Claude Code** | `2.1.358` | `--resume <session-id>`, `--print`, `--bg` (при занятой сессии стартует копию) | `https://code.claude.com/docs/en/cli-reference` |
| **agy** | `1.6.4` | `--conversation <id>`, `--print`; локальный Connect HTTP+JSON `product.v1.ConversationService` (`CreateConversation`, `ListConversations`, `GetConversation`, `UpdateConversation`, `DeleteConversation`) | `https://antigravity.google/docs/cli/conversations/` |

### Подтверждённые пробелы относительно полного контракта обратного вызова

Одного наличия `--resume <session-id>` / `--conversation <id>` и `--print` (а также read-only `ConversationService.GetConversation` у `agy`) **недостаточно** для безопасного боевого адаптера. Для каждого клиента отдельно остаются незакрытые обязательные требования:

| Требование контракта Artel | Статус для Claude Code (`2.1.358`) | Статус для agy (`1.6.4`) |
| --- | --- | --- |
| **1. Канонический формат и стабильность адреса диалога** (без `latest`/`active`, с точной валидацией и нормализацией) | Не подтверждено: известен сам флаг `--resume <session-id>`, но не зафиксирована строгая грамматика и каноническая нормализация `<session-id>` для явной привязки. | Не подтверждено: известен флаг `--conversation <id>`, но не зафиксирована строгая грамматика и каноническая нормализация `<id>` для явной привязки. |
| **2. Read-only проверка поддержки и цели при подключении (`Check`)** без запуска хода и без побочных эффектов | Пробел: `--resume` и `--print` запускают выполнение; штатный read-only локальный запрос состояния конкретного `<session-id>` не подтверждён. | Закрыто на уровне `ConversationService`: `GetConversation` читает метаданные конкретного `conversationId` без запуска хода (при наличии `ANTIGRAVITY_LS_ADDRESS` + `ANTIGRAVITY_CSRF_TOKEN`). |
| **3. Проверка занятости диалога (`session_busy`)** до отправки и повторно перед необратимым запуском | Пробел: CLI-флаги не дают read-only проверки занятости; `--bg --resume` при уже работающей сессии явно запускает копию. | Закрыто на уровне `ConversationService`: `GetConversation` возвращает `state.runState` (`RUN_STATE_IDLE` / `RUN_STATE_RUNNING` / `RUN_STATE_CANCELLING`). |
| **4. Доставка ответа в уже открытый интерактивный диалог** (без имитации ввода в терминал) | Пробел: `--print` предназначен для неинтерактивного вывода; не доказано, что `--resume <session-id> --print` доставляет и отображает ответ внутри уже открытого интерактивного диалога без конфликта состояния сессии. | **Ключевой пробел:** `ConversationService` поддерживает `prompt` только в `CreateConversation` (новый диалог), а документированного RPC для отправки хода в **существующий** диалог нет; `--conversation <id> --print` остаётся неинтерактивным CLI-вызовом. |
| **5. Детерминированная квитанция запуска и классификация ошибок (`accepted` vs `retryable_failure` vs `unknown`)** | Пробел: не доказано, как гарантированно отличить доказанный отказ до старта хода (допустим повтор с backoff) от неопределённого исхода после старта (обязательна остановка `unknown` без автоповтора), и как получить стабильный `client_ref`. | Пробел: не доказано, как гарантированно отличить доказанный отказ до старта хода от неопределённого исхода после старта, и как получить стабильный `client_ref`. |
| **6. Подтверждение обработки и ответа без расширения полномочий** | Пробел: не проверено, можно ли доставить фиксированный служебный пакет `artel_callback_v1` без флагов расширения прав/инструментов и с гарантированным выполнением `artelctl callbacks ack` / `confirm-reply` после публикации ответа. | Пробел: не проверено, можно ли доставить фиксированный служебный пакет `artel_callback_v1` без флагов расширения прав/инструментов и с гарантированным выполнением `artelctl callbacks ack` / `confirm-reply` после публикации ответа. |

### Условие подключения реальных адаптеров на отдельном этапе

Подключение боевого адаптера для Claude Code или agy вынесено в отдельный этап и допускается только после того, как для конкретного клиента будут подтверждены все шесть пунктов выше:

1. Зафиксирован штатный нетерминальный транспорт/интерфейс клиента (без имитации клавиш и без автовыбора «последнего чата»).
2. Доказаны read-only проверка поддержки/существования цели, обнаружение активного хода (`session_busy`), доставка в целевой диалог, квитанция запуска и классификация `unknown` без расширения прав.
3. Реализован адаптер с собственной функцией `NormalizeConversationID` и покрыт изолированными тестами по образцу `CodexAppServerAdapter` до включения в `DefaultCallbackClientRegistry` / `DefaultRegistry`.
