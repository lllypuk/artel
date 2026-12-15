# Обратный вызов инициатору после окончания хода (эпик 4б)

Документ описывает архитектуру, протокольный выбор, гарантии безопасности и воспроизводимый сценарий закрытого пилота для отдельного, явно включаемого владельцем получателя обратного вызова (`artelctl callbacks`), который продолжает ждать после завершения хода инициатора и позволяет доставить **один краткий ответ на русском в том же исходном диалоге** при появлении решения (`decision_requested`), блокировки (`work_blocked`) или завершения запроса (`request_completed`).

Связанные документы: [Архитектура Artel v3](README.md) · [Руководство разработчика и CLI](../development.md) · [Сквозная приёмка](../../tests/e2e/README.md) · [HTTP API](../../api/openapi.yaml)

## Контекст и граница относительно существующих режимов

- **Активный ход (`artelctl requests watch --until attention`)** остаётся прежним и работает только пока инициатор находится внутри активного хода.
- **Пассивный `agterm` (`artelctl notifications`, режим `notify_only`)** не изменён: он по-прежнему передаёт только непрозрачный пассивный сигнал без ввода в терминал, без перенаправления в Codex и без автовозобновления.
- **Реакция на блокировки (`artelctl block-reactions`)**, **ручной режим Pi (`artelctl observer` / `artelctl delivery`)** и **граница локальной поставки** (локальная проверенная Git-ревизия без `git push`, PR, публикации и деплоя) не изменены.

## Выбор протокола для первого адаптера Codex

По результатам разведки Codex CLI 0.177.4 сравнивались два штатных пути:

1. **`codex queue --thread UUID --message TEXT --resume`** — проще на вид, но по `codex queue --help` при неудаче возобновления команда может завершиться с кодом `0` и предупреждением, а также не имеет read-only проверки поддержки и состояния конкретного диалога на этапе подключения.
2. **Локальный управляемый Codex App Server по Unix WebSocket (`thread/read` + `thread/resume` + `turn/start`)** — выбран как минимальный надёжный путь:
   - **Явная проверка поддержки при подключении (`artelctl callbacks check` и старт `receive`)**: клиент открывает явный Unix-сокет (`--codex-socket`), выполняет RFC 6455 WebSocket handshake и JSON-RPC `initialize` + `initialized` + `thread/read` (`{"threadId": "<UUID>", "includeTurns": false}`), проверяя совпадение `thread.id` и наличие **распознанного** `thread.status` (`idle`/`notLoaded`/`active`). Неподдерживаемый транспорт (не-WebSocket HTTP, не сокет), отсутствие методов (`-32601`), отсутствие или нераспознанное значение `thread.status` (при котором нельзя надёжно исключить активный ход) классифицируются как `unsupported_client`, а временные сбои соединения/обрыв сокета при upgrade, отсутствие/закрытие диалога — как `client_unavailable` / `session_unavailable` / `session_closed`. Команда `artelctl callbacks check` возвращает структурированный JSON `CapabilityReport` и код выхода `3` при любом `supported=false` (включая временную недоступность). Долгоживущий `artelctl callbacks receive` немедленно завершается с кодом `3` и событием `client_unsupported` только при `unsupported_client`, а при временной недоступности клиента/сессии остаётся работать с SSE, `0600`-курсором и backoff, чтобы автоматически доставить сохранённое событие после переподключения.
   - **Учёт активного хода инициатора на обеих стадиях (`thread/read` и `thread/resume`)**: если `thread/read` **или** ответ `thread/resume` сообщает активный ход (`active` / `running` / `busy`), несовпадение `thread.id` или невалидный/отсутствующий `status`, адаптер отказывается от вызова `turn/start` и возвращает `retryable_failure` (`session_busy`/`session_unavailable`) либо `unsupported_client`.
   - **Без переопределения полномочий и fail-closed после `turn/start`**: `thread/resume` передаёт только `{"threadId": "<UUID>", "excludeTurns": true}`, а `turn/start` — только `{"threadId": "<UUID>", "input": [{"type": "text", "text": "<FIXED_PAYLOAD>"}]}` без параметров `approvalPolicy`, `sandbox`, `model` и без изменения настроек клиента. После отправки `turn/start` статус `accepted` фиксируется **только** при положительной квитанции запуска с валидным идентификатором хода (`turn.id` / `turnId` без отказанного статуса и без чужого `threadId`); `result: null`, `{}` и произвольные объекты без квитанции, а также любая ошибка RPC после записи `turn/start` (кроме однозначного `-32601 Method not found` -> `unsupported_client`) переводятся в `unknown` (`ambiguous_response`) без автоповтора.

## Обобщённый контракт в ядре

Ядро (`internal/domain/callbacks.go`, `internal/store/request_callbacks.go`, `internal/api/request_callbacks.go`, `internal/callbacks/receiver.go`) не зависит от Codex и WebSocket:

- **Хранилище (SQLite, схема v19)**: таблицы `request_callback_bindings`, `request_callbacks` и `request_callback_attempts` в `arteld`, маршруты `/acp/v1/requests/{request}/callback-binding` и `/acp/v1/callbacks/*` строго с владельческой авторизацией (гранты агентов ACP, токены `observer`, `delivery` и `block-reactions` отклоняются с HTTP `401`, а `--agent-file` отклоняется CLI с кодом `2`).
- **Явная привязка**: `artelctl callbacks bind --request <REQ_UUID> --client codex --conversation <THREAD_UUID>` требует полный канонический 36-символьный UUID диалога. Автовыбор последнего чата (`latest`, `active`, префиксы, переменные окружения), ввод в терминал и изменение настроек клиента запрещены.
- **Интерфейс адаптера (`internal/callbacks/adapter.go`)**: `Adapter` определяет `Client()`, `Check(ctx, conversationID) CapabilityReport` и `Dispatch(ctx, conversationID, payload, beforeSend PreSendGuard) DispatchResult`. Перед необратимой внешней отправкой (в адаптере Codex — повторно после завершения `thread/resume` и непосредственно перед записью `turn/start`) обязательный `beforeSend` вызывает `verifyPreExecFreshness` в `arteld`, подтверждая актуальность именно этой попытки (`state='dispatching'`, `active_attempt_id`), активной привязки и источника события; при недоступности демона, рестарте (`unknown/daemon_restart`), смене/отзыве привязки, устаревшем событии или отмене отправка прерывается до записи `turn/start` без перезаписи `unknown` и без слепого повтора. `CodexAppServerAdapter` (`internal/callbacks/codex.go`) реализует этот контракт поверх чистого stdlib RFC 6455 Unix WebSocket клиента (`internal/callbacks/ws_unix.go`).

## Разделение стадий, метки времени и защита от дублей

В каждой записи `RequestCallback` и в ответе `artelctl callbacks show` строго разделены этапы и отдельные метки времени (отсутствующие этапы остаются `null`, а не `0`):

| Этап | Состояние | Метка времени | Что доказывает |
| --- | --- | --- | --- |
| Событие сохранено | `pending` | `event_created_at`, `created_at` | Событие (`decision_requested` / `work_blocked` / `request_completed`) транзакционно сохранено в SQLite вместе с `request_events` до продвижения курсора |
| Принято клиентом | `accepted` | `accepted_at` | Клиент принял запрос/запустил ход (`turn/start` вернул JSON-RPC `result`, опционально сохранён `client_ref`). **Не доказывает обработку или ответ.** |
| Подтверждение обработки | `processing` | `processing_confirmed_at` | Инициатор явно вызвал `artelctl callbacks ack --callback <ID> --expected-version <V>` |
| Ответ в диалоге | `replied` | `replied_at` | Инициатор явно вызвал `artelctl callbacks confirm-reply --callback <ID> --expected-version <V>` после публикации одного краткого ответа на русском (при выборе — с вариантами и рекомендацией) |

В `callbacks show` и `callbacks details` также вычисляется объект `timing` (`event_to_saved_ms`, `event_to_accepted_ms`, `event_to_processing_ms`, `event_to_replied_ms`, `accepted_to_processing_ms`, `processing_to_replied_ms`, `accepted_to_replied_ms`), что позволяет отдельно измерять время до сохранения события, принятия клиентом, начала обработки и фактического ответа владельцу.

### Минимальные фиксированные служебные данные без утечек

В `turn/start` передаётся строго фиксированный пакет `artel_callback_v1` (проверяемый `IsFixedCallbackPayload`), содержащий только канонические идентификаторы (`callback_id`, `request_id`, `event_id`, `kind`) и статическую инструкцию на русском: прочитать состояние и детали через авторизованный CLI (`artelctl callbacks details --callback <ID>`), при статусе `dispatching` дождаться перехода в `accepted`, подтвердить обработку только из `accepted` (`ack`), публиковать один краткий ответ на русском (при выборе с вариантами и рекомендацией) **только после успешного собственного `ack`**, не отвечать повторно при дубле/конфликте или статусе `unknown`/`processing`/`replied`, и после публикации подтвердить ответ (`confirm-reply`). Чтобы эти команды и сгенерированные в `callbacks details` команды `artelctl requests show|channel|decisions|answer|review|result` без встроенных путей и секретов работали с изолированным демоном, все подкоманды `artelctl callbacks` и владельческий режим `artelctl requests` читают адрес и файл токена владельца из флагов `--endpoint` / `--token-file` либо из окружения `ARTEL_ENDPOINT` / `ARTEL_TOKEN_FILE` (явные флаги всегда приоритетны; запасные значения — `http://127.0.0.1:7331` и XDG-путь по умолчанию). Агентский путь (`--agent-file` и `ARTEL_REQUEST_CREDENTIAL_FILE`) строго изолирован от владельческих переменных окружения (`ARTEL_ENDPOINT` и `ARTEL_TOKEN_FILE`), а одновременное задание `ARTEL_REQUEST_CREDENTIAL_FILE` и `ARTEL_TOKEN_FILE` (или `--token-file`) отклоняется с кодом `2` (`choose one credential`) для исключения смешения полномочий. Цель запроса, тексты вопросов, варианты, рекомендация, переписка канала, текст итога/проверки, пути файловой системы и секреты никогда не попадают в WebSocket-фреймы и NDJSON-логи получателя.

### Сохранение события, восстановление и запрет слепого повтора

- **Сохранение до продвижения курсора**: события материализуются в `request_callbacks` в одной немедленной транзакции SQLite с `request_events`, а `callbacks receive` в обработчике SSE синхронно проверяет наличие сохранённой записи в `arteld` **до** атомарной записи `0600`-файла `--cursor-file`.
- **Дедупликация**: уникальный индекс `request_callbacks_dedupe_live` по `(request_id, kind, source_id)` и глобальная сериализация `(client, conversation_id)` исключают повторную отправку при повторе фреймов SSE, перезапуске получателя и поздней/повторной привязке.
- **Потеря подтверждения**: `claim`, `attempts`, `ack`, `confirm-reply` и `resolve` защищены `Idempotency-Key` и CAS `expected_version`. Повтор с исходным `--request-id` возвращает точную сохранённую квитанцию (в том числе если привязка была снята/заменена или событие закрыто уже после фиксации `ack`); повтор с новым ключом после `processing` / `replied`, устаревания события или отзыва привязки отклоняется с HTTP `409`.
- **Смена или снятие привязки (`unbind` / `bind --expected-version`)**:
  - Пока по запросу выполняется попытка в состоянии `dispatching` (например, во время `thread/read`, `thread/resume` или `turn/start`), `unbind` и замена целевого диалога отклоняются транзакционно с HTTP `409` до завершения попытки или её явного перевода в `unknown` (`callbacks resolve --action unknown`). **Важно:** ручной перевод `resolve --action unknown` меняет только состояние в `arteld` и не останавливает живой процесс `callbacks receive` и не закрывает его активный сокет — перед переводом в `unknown` необходимо остановить или убедиться в завершении прежнего получателя.
  - После окончания `dispatching` снятие или замена привязки переводит `pending` и ещё не подтверждённые инициатором `accepted` (без `ack`) записи старой привязки в `superseded` (`binding_revoked` / `binding_changed`, с сохранением `accepted_at` и ссылкой `replacement_callback_id`), так что старый диалог получает `409` на свежий `ack`, а активное событие не теряется из-за индекса дедупликации и материализуется для новой привязки.
  - Записи в `processing` / `replied` / `dismissed` не отменяются и не дублируются на новой привязке (уже начатая обработка может завершить `confirm-reply` и повторить исходный `ack` по `--request-id`).
  - Записи в `unknown` не отправляются автоматически после смены привязки до явного решения владельца (`callbacks resolve`). При этом `resolve --action accepted` допускается только пока исходная привязка и источник события ещё активны (для отозванной/заменённой привязки или устаревшего источника возвращается HTTP `409`, сохраняя `unknown`, чтобы не возникал тупик, в котором невозможны ни `ack`, ни перенос на новую привязку); после проверки старого диалога владелец может явно разрешить `unknown` через `--action pending` (перенос на текущую активную привязку только после подтверждения недоставки), `--action processing` / `replied` или `--action dismissed`.
- **Неизвестный исход**: обрыв сокета, таймаут, прерывание или неоднозначный ответ после отправки `turn/start`, а также аварийный перезапуск `arteld` во время `dispatching` (`RecoverCallbacks` -> `unknown` / `daemon_restart`) переводят запись в `unknown` и **навсегда останавливают автоматический повтор**. Дальнейшее решение принимает владелец после проверки исходного диалога через `artelctl callbacks resolve --action unknown|pending|accepted|processing|replied|dismissed`.

## Воспроизводимый сценарий закрытого пилота

### Автоматическая проверка на изолированных фейках (без реального Codex)

```sh
make test-callbacks-e2e
```

Сценарий [`tests/e2e/callbacks_acceptance.py`](../../tests/e2e/callbacks_acceptance.py) поднимает временный `arteld`, loopback SSE-прокси, локальный подставной Codex App Server по Unix WebSocket и проверяет:

1. Явную диагностику неподдерживаемых клиентов (`agterm`, не-WebSocket HTTP, отсутствие `status` или `thread/read` `-32601` -> код выхода `3` и `client_unsupported`, 0 вызовов `turn/start`).
2. Активный ход (включая случай, когда `thread/read` видит `idle`, а `thread/resume` — `active` -> `session_busy`, 0 вызовов `turn/start`) -> завершение хода (`idle`) -> `thread/resume(excludeTurns:true)` + `turn/start` без переопределения полномочий и без утечек секретов, путей и текстов события.
3. Окно гонки `dispatching -> accepted` (инициатор запускается из доставленного пакета `turn/start` до возврата квитанции `turn/start` получателю, наблюдает `dispatching`, ждёт без `ack` и без ответа, а после фиксации `accepted` исполняет дословные команды `artelctl callbacks details|ack|confirm-reply` из пакета через `ARTEL_ENDPOINT` / `ARTEL_TOKEN_FILE`), разделение `accepted_at`, `processing_confirmed_at` и `replied_at`, проверку `timing`, отказ на дубле доставки и на новом ключе, повтор после потери подтверждения с тем же `--request-id`, обрыв SSE и перезапуск получателя без повторного ответа.
4. Отключение подставного клиента на время `request_completed` -> сохранение события и backoff `client_unavailable` -> переподключение -> однократную доставку и совпадение `callbacks details --format text` с `requests result --format text`.
5. Неоднозначные ответы после `turn/start` (RPC error и пустой `result:{}` -> `unknown` / `ambiguous_response` без автоповтора), реальную блокировку `work_blocked` (включая чтение сообщения о блокировке через дословную команду `commands.request_channel` из `callbacks details` в окружении `ARTEL_ENDPOINT` / `ARTEL_TOKEN_FILE` и проверку изоляции `--agent-file`), обрыв после `turn/start` (`unknown` / `transport_disconnected`) без слепого автоповтора при рестарте получателя, `SIGKILL` демона во время `dispatching` (`unknown` / `daemon_restart`), гонку `unbind`/`bind` при задержанном `thread/resume` (`409`), замену неподтверждённого `accepted` на новый диалог с отказом на старый `ack`, сохранение повтора квитанции `ack` после `unbind` без дублей при повторной привязке, рестарт и недоступность демона при живом получателе во время `thread/resume` (обязательный `beforeSend` прерывает отправку с 0 вызовами `turn/start`, сохраняя `unknown/daemon_restart` и перенос на новую привязку только после явного `resolve --action pending`), границы авторизации (`401`) и нетронутую пассивную привязку `agterm` (`notify_only`).

### Порядок закрытого живого пилота (только после отдельного разрешения владельца)

1. Запустить изолированный `arteld`, зарегистрировать проект, создать запрос и получить `REQUEST` и канонический `THREAD_UUID` исходного диалога Codex. В локальном окружении процесса, где инициатор запускает `artelctl`, заранее экспортировать `ARTEL_ENDPOINT` и `ARTEL_TOKEN_FILE` (и при необходимости добавить каталог бинарников в `PATH`), чтобы дословные команды `artelctl callbacks details|ack|confirm-reply` из пакета `artel_callback_v1` обращались к изолированному демону без передачи путей и секретов в WebSocket-фреймах:
   ```sh
   export ARTEL_ENDPOINT="http://127.0.0.1:<PORT>"
   export ARTEL_TOKEN_FILE="$ARTEL_TMP/private/owner.token"
   ```
2. Запустить локальный управляемый Codex App Server на приватном Unix-сокете `CODEX_SOCKET` и проверить поддержку до привязки:
   ```sh
   "$ARTELCTL" callbacks check --client codex --codex-socket "$CODEX_SOCKET" --conversation "$THREAD_UUID"
   ```
3. Явно привязать запрос к исходному диалогу и запустить получатель в отдельном процессе:
   ```sh
   "$ARTELCTL" callbacks bind --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN_FILE" \
     --request "$REQUEST" --client codex --conversation "$THREAD_UUID"

   "$ARTELCTL" callbacks receive --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN_FILE" \
     --request "$REQUEST" --client codex --codex-socket "$CODEX_SOCKET" \
     --cursor-file "$ARTEL_TMP/private/callback-$REQUEST.cursor.json"
   ```
4. Завершить ход инициатора в диалоге. После события `decision_requested`, `work_blocked` или `request_completed` инициатор возобновляется в том же диалоге, вызывает `artelctl callbacks details`, `ack`, публикует один краткий ответ на русском (при выборе — с рекомендацией) и вызывает `confirm-reply`.
5. Проверить хронологию и интервалы через `artelctl callbacks show --callback <CB_ID>` и при необходимости снять привязку через `artelctl callbacks unbind --request "$REQUEST"`.

## Ограничения

- **Наличие управляемого Unix WebSocket App Server**: адаптер `codex` требует явно переданный локальный Unix-сокет управляемого Codex App Server (`--codex-socket`); автоматический поиск сокетов или последнего чата не выполняется.
- **Граница проверки при подключении**: read-only проверка `callbacks check` (и стартовая проверка `receive`) подтверждает WebSocket-протокол, `initialize` и `thread/read(includeTurns:false)` для конкретного `threadId`, не запуская ход; поддержка `thread/resume` и `turn/start` окончательно проверяется при первой отправке (при `-32601` диагностируется как `unsupported_client` без перехода в `unknown`).
- **Окно гонки `dispatching -> accepted` и дисциплина инициатора**: клиент может запустить ход инициатора сразу после `turn/start`, на доли секунды раньше фиксации `accepted` в `arteld`. Поэтому фиксированная инструкция требует дождаться `accepted` и публиковать ответ **только после успешного собственного `ack`** (при конфликте, дубле или `unknown` ответ не публикуется). Соблюдение этой инструкции живой моделью оценивается отдельно на пилоте.
- **Необходимость явного подтверждения от инициатора**: успех `turn/start` с валидной квитанцией хода фиксирует только `accepted_at`. Если инициатор аварийно завершится между выводом ответа в диалог и вызовом `confirm-reply`, запись останется в `accepted` или `processing` до явной проверки и подтверждения/разрешения владельцем — автоматической повторной отправки не происходит.
- **Неизвестный исход после `turn/start` или `daemon_restart` и остаточное микроокно перед записью сокета**: хотя обязательный `PreSendGuard` перепроверяет актуальность попытки и привязки сразу после `thread/resume` непосредственно перед записью `turn/start`, между успешным ответом локальной проверки и записью фрейма в Unix-сокет остаётся неустранимое микросекундное окно межпроцессного взаимодействия без 2PC. Поэтому после `daemon_restart` или при зависшем `dispatching` необходимо сначала остановить/подтвердить выход прежнего получателя (сам по себе `resolve --action unknown` не прерывает живой сокет), вручную сверить исходный диалог и только затем выполнить явный `artelctl callbacks resolve` (`--action accepted` доступен только пока исходная привязка и источник активны; при сменённой привязке используйте `--action pending` после подтверждения недоставки, либо `processing` / `replied` / `dismissed`). Даже при попадании в это микроокно запись переходит в `unknown`, где свежий `ack` запрещён (`409`), что предотвращает повторный ответ инициатора.
- **Живой пилот с настоящим Codex CLI 0.177.4** не запускается автоматически в тестах и остаётся отдельной проверкой после одобрения владельца.
