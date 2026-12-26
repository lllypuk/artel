# v0.3.0 · 5. Польза на токен: самопроверка перед первым ревью

Реализован в `main` (`99d56d7`, `artel-efficiency pilot` и протокол; живой пилот на трёх парах — отдельно) · 26 декабря 2026 · P1 · база `main` на `37af3cd`. [Бэклог, п. 5](../README.md#поток-задач-и-повторное-ревью) · [дорожная карта](../../roadmap.md#поток-задач-и-приёмка) · [замер 23 декабря](../../experiments/agent-efficiency/20261223/README.md).

## Цель и границы

Подготовить воспроизводимый протокол, автономный пример и офлайн-анализатор для пилота «польза на токен» на трёх сопоставимых парах целей (`baseline` против `self_check`). Инструмент проверяет, снижает ли компактная самопроверка перед первым ревью расход токенов на принятый результат без роста ручной работы владельца и с допустимым ростом полного времени не более 10%.

**Границы реализации:**
- Добавить отдельный opt-in подрежим `artel-efficiency pilot` (`--manifest PATH`, `--format text|markdown|json`, `--output PATH`) и версионированный формат манифеста `artel_token_utility_pilot_v1` в `internal/efficiency` и `cmd/artel-efficiency`.
- Подготовить протокол проведения пилота, компактный шаблон самопроверки и классификации возвратов, а также воспроизводимую синтетическую фикстуру в `docs/experiments/agent-efficiency/token-utility/`.
- **Не менять** `arteld`, SQLite, HTTP API, `artelctl`, TUI, существующий `artel-efficiency [analyze]` / `artel_efficiency_bundle_v1`, `scripts/pre-mr`, `Makefile`, CI, профили агентов и глобальные навыки.
- **Не добавлять** нового агента, обязательный дополнительный вызов модели или полное ревью каждой карточки.
- **Не совмещать** с пилотом порядка проверок (`check-order`, п. 3). Живой пилот на трёх реальных парах целей остаётся отдельным шагом после согласования владельца.

## Минимальный контракт `artel_token_utility_pilot_v1`

Строго офлайн, только чтение локальных файлов, детерминированный вывод (без часов, Git, демона, SQLite, моделей и `revmux`). Запрещены дубликаты ключей JSON, неизвестные поля, симлинки и выход путей `source_file` за каталог манифеста.

### Реестр пар, целей и попыток

- **Инварианты пилота (`invariants`):** единый проект, профили координатора, разработчика и ревью (`review_profile`, плюс опциональный `review_confirm_profile`, применяемый после первого завершённого `passed`/`failed` раунда; при пропуске `review_confirm_profile` по правилу Artel используется `"hybrid-final"`), фиксированный набор проверок (`checks_profile`), режим порядка проверок (`check_order_mode`, идентичный в обоих рукавах), границы полномочий (`permissions_boundary`) и неизменный `max_review_rounds >= 1`.
- **Три сопоставимые пары (`pairs`, ровно 3 для итогового решения):** в каждой паре ровно две заранее зарегистрированные цели — `arm: "baseline"` и `arm: "self_check"` с зафиксированной границей приёмки и обоснованием сопоставимости.
- **Непринятые цели не исключаются:** `outcome` ∈ `accepted_autonomous | accepted_with_owner_help | accepted_with_manual_followup | rejected_or_incomplete`. Расход и время всех попыток непринятых целей входят в числитель показателей на принятый результат соответствующего рукава.
- **Закрывающая сверка реестра попыток:** цель может указывать `expected_request_ids` и/или `flow_history_file` (сохранённый `artelctl stats flow --project PROJECT_UUID --unit UNIT_UUID --json`); при наличии `stats reviews` сверяются также все его раунды. В контракте `v1` для `flow_history_file` сверяются `project_id`, `window` (`as_of`/`to`/`from`), `unit.item` (`unit_id`, `boundary`, `state`, `attempts_count`, `external_assisted`) и `unit.attempts[]` (`attempt_seq`, `request_id`, `state`, `created_at`, `review_rounds`, `review_telemetry`, `external_completion`, `waits.{active_acp_ms,review_run_wait_ms,human_responder_wait_ms}`, `usage`). Выпавшая неудачная попытка или раунд фиксируются как пробел полноты (`incomplete_data`).
- **Самопроверка (`self_check`):** обязательна для `arm: "self_check"` и запрещена для `arm: "baseline"`. Включает до **5 правил** для изменений состояний/прав (`rule_id`, `mutation_sites`, `readers`, `forbidden_outcome`), подтверждение таблицы сценариев разработчика (`dev_scenario_table_checked`), независимый случай координатора (`coord_independent_case`: порядок/отзыв/перезапуск) и явное отсутствие нового агента, обязательного доп. вызова модели или полного ревью каждой карточки.
- **Учёт всех попыток без двойного счёта (`attempts`):** `kind` ∈ `acp_request | review_round | manual_followup`.
  - Уникальный `attempt_id` в пределах пилота.
  - Уникальный `request_id` среди попыток `acp_request` (один запрос не может быть учтён дважды).
  - Уникальная пара `(review_task, review_run)` среди попыток `review_round` (один раунд `revmux` не может быть учтён дважды).
  - При указании `source_file` (сохранённый локальный отчёт `artelctl stats request`, `artelctl stats reviews` или `revmux` JSON) анализатор отклоняет карточку `stats task` (`card_id`) и суженное окно (`from`/`to`), сверяет `project_id`, `request_id` / `(scope.task, scope.run)` и требует **точного равенства** сопоставимых счётчиков (`total`, `output`, `cache_read`, `cache_write`, `total_turns`) и отсутствия скрытых `missing_turns`/`overflow`/`degraded`.
- **Раздельный расход и сверка нулей (`usage`):**
  - Раздельные nullable-счётчики по этапам (`acp_request`, `review_round`, `manual_followup` и сводно): `input_uncached`, `output`, `cache_read`, `cache_write`, `thought` (опционально), `total`, плюс покрытие (`reported_turns`, `missing_turns`, `total_turns`, `overflow`) и стоимость отдельно по валютам (`cost_by_currency`).
  - `NonCachedReadRemainder` (`total - cached_read`) **никогда** не подставляется вместо `input_uncached`; при `token_accounting_basis != "uncached_split_verified"` фиксируется пробел полноты.
  - Нулевое значение в любой попытке с `reported_turns > 0` (включая `status == "cancelled"`) по любому из счётчиков `input_uncached`, `output`, `cache_read`, `cache_write`, `total` без `zero_reconciled: true` и пояснения считается неподтверждённым нулём и блокирует заявление экономии.
- **Классификация возвратов (`review_returns`):** каждое блокирующее замечание привязано к конкретной попытке `attempt_id` (`review_round`), фиксирует `round`, `finding_id`, `rule_id`, `condition`, `observed_failure`, `reproduction`, `classification` ∈ `repeat | same_rule_other_case | new_defect`, при `repeat` — обязательную отметку проверки всех мест правила (`all_rule_sites_checked_before_next_round`), и сверяется по числу и `finding_id` с `gating_count`/`findings` привязанного `revmux`-артефакта. Пустой список без реального подтверждённого 1-го чистого раунда не считается проходом с первого раунда.

### Критерии решения и стоп-сигналы

Порядок приоритета итогового `decision` (fail-closed):

1. **`stop` (не стирается):** если по любой цели зафиксирован пропуск `major`/`critical` за 7 суток после приёмки (`missed_major_or_critical > 0`), потеря данных (`data_loss: true`) или повтор внешнего действия (`duplicate_external_action: true`). Все поля `post_acceptance_7d` nullable: `data_loss` и `duplicate_external_action` должны быть явно указаны для **каждой** цели (включая непринятые), а `observed: true` и `missed_major_or_critical` — для каждой принятой цели; пропуск обязательного поля означает `incomplete_data`, а не `false`. `economy_claim_allowed = false`.
2. **`protocol_violation`:** нарушение инвариантов пилота (число правил `> 5`, лишний агент/модель, самопроверка в `baseline` или её отсутствие в `self_check`, непроверенные места правила при `repeat`, неровное число пар `!= 3`).
3. **`incomplete_data`:** любой пробел полноты токенов, неподтверждённый ноль, переполнение, неизвестный `owner_manual_ms` или `total_acceptance_ms`, пропуск попытки/раунда из реестра либо незавершённое 7-суточное наблюдение. `economy_claim_allowed = false`.
4. **`continue_pilot`:** все 3 пары полные, без нарушений и стоп-сигналов, и одновременно выполнены четыре условия:
   - снижен расход токенов на принятый результат (`self_check_tokens * baseline_accepted < baseline_tokens * self_check_accepted`, точная арифметика `big.Int`; денежная стоимость оценивается отдельно по валютам);
   - минимум в **2 из 3 пар** меньше повторов и переделок без регрессии по второй метрике (а если обе цели в паре подтверждённо приняты с 1-го раунда — сравниваются ходы и попытки без сложения разных единиц);
   - время ручной работы владельца не выросло ни в сумме, ни в расчёте на принятый результат;
   - рост полного времени до приёмки в расчёте на принятый результат не превышает 10% (`10 * self_check_ms * baseline_accepted <= 11 * baseline_ms * self_check_accepted` в `big.Int`).
   - Явно возвращается `rule_change_authorized: false` (три пары дают основание продолжить проверку, но не менять правила для всех проектов). CLI `--output` защищён от перезаписи манифеста и входных артефактов.
5. **`no_benefit`:** данные полные, стоп-сигналов нет, но критерии `continue_pilot` не выполнены.

### Сигналы размера работы (отдельный advisory-слой)

Необязательный блок `size_signals` на цели (`added_impl_lines`, `acp_to_first_review_ms`, `round1_gating_findings`) формирует отдельные информационные сигналы при `>= 1500` добавленных строках реализации, `>= 45 мин` / `>= 60 мин` ACP до первого ревью и `>= 5` блокирующих замечаниях в 1-м раунде (`advisory_only: true`). Пороги никогда не вызывают автоотказ и не влияют на `decision`.

## План задач

- [x] **Задача 1. Модель данных, парсер и строгая валидация `artel_token_utility_pilot_v1`** (`internal/efficiency/pilot_types.go`, `pilot_load.go`): строгий JSON-декодер (запрет дубликатов ключей и неизвестных полей), защита путей `source_file` и `flow_history_file` от симлинков и traversal, кросс-проверка сохранённых `artelctl stats request`, `artelctl stats reviews`, `artelctl stats flow --project PROJECT_UUID --unit UNIT_UUID --json` и `revmux` JSON, защита от двойного учёта попыток и раундов.
- [x] **Задача 2. Анализатор и рендеринг (`text`, `markdown`, `json`)** (`internal/efficiency/pilot_analyze.go`, `pilot_render.go`, `cmd/artel-efficiency/main.go`): точная целочисленная арифметика (`addInt64Checked`, `big.Int`), сверка нулей, попарное сравнение возвратов/ходов, нестираемые стоп-сигналы, раздельная оценка стоимости по валютам, advisory-сигналы размера работы, подключение подкоманды `artel-efficiency pilot` с защитой `--output` без изменения `analyze`.
- [x] **Задача 3. Тесты, протокол и воспроизводимый пример** (`internal/efficiency/pilot_test.go`, `cmd/artel-efficiency/main_test.go`, `docs/experiments/agent-efficiency/token-utility/`, `docs/plans/README.md`, `CHANGELOG.md`): red-cases (непринятая цель и провальная 1-я попытка в числителе, пропуск попытки в `flow_history_file`, двойной учёт `request_id`/`revmux`, неподтверждённый ноль вкл. `cancelled`, `NonCachedReadRemainder` не заменяет `input_uncached`, граница `+10%` и `+1 мс`, знаменатель при разном числе принятых, пара с подтверждённой приёмкой в 1 раунде, нестираемый стоп-сигнал, `advisory_only` сигналы размера, конфликт с `source_file`, защита `--output`, изоляция `analyze`), плюс воспроизводимая синтетическая фикстура 3 пар и проверка через `make lint test build`, `revmux` и `scripts/pre-mr`.
