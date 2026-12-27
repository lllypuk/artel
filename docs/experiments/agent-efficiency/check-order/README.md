# Протокол сравнения порядка проверок (`pre-mr` и `revmux`)

[План v0.3.0 п. 3](../../../plans/completed/20261225-check-order.md) · [бэклог](../../../plans/README.md#поток-задач-и-повторное-ревью) · [исходный замер эпика 20](../20261223/README.md#сверка-после-шести-слияний).

**Статус:** подготовлен протокол и офлайн-анализатор `scripts/check_order.py`. Живой пилот на шести задачах ещё не проводился; инструмент не выдаёт разрешений на слияние или поставку.

## Цель сравнения

Проверить на трёх сопоставимых парах два независимых эффекта:

1. **Задержка до возможности правки после отрицательного вердикта `revmux`:** сколько времени разработчик не мог менять файлы из-за занятого проверкой каталога (`pre_mr_blocking_ms`) и сколько прошло от вердикта `V = stats.finished_at` до подтверждённой доступности каталога (`editable_delay_ms`, цель `< 60 000 мс`) и первой правки (`first_edit_delay_ms`).
2. **Влияние на лидтайм до поставки:** сокращение медианы `delivered - commitment` на трёх полных парах (`>= 20%`) без скрытой деградации на проходах с первого раза и без роста пропущенных дефектов за 7 суток после слияния.

## Порядок A и B и выбор пар

До старта выбрать три пары (шесть поставляемых целей в одном проекте) сопоставимого размера, риска, области, набора проверок и границы поставки. Задать порядок **A/B, B/A, A/B**. Зафиксировать исполнителя, модели, профили, лимит раундов и одинаковые правила быстрых проверок (`make lint test` после правок, `make lint test build` на этапах, целевые регрессии по риску). Не совмещать с пилотом самопроверки из п. 5 бэклога и не заменять неудачные цели задним числом.

- **A — параллельно:** после общих быстрых проверок на чистом `HEAD` одновременно запустить `revmux` и неизменённый `bash scripts/pre-mr "$base"` в одном рабочем каталоге. На возврате не менять файлы до фактического окончания всех процессов `pre-mr` в каталоге. Отсутствие перекрытия интервалов фиксируется как отклонение от протокола.
- **B — после ревью:** до и между раундами `revmux` выполнять только общие быстрые проверки, без полного `pre-mr` на отклонённых ревизиях. После получения полного прохода (`review_end` с `gate_passed: true`, `gating_count: 0`, `degraded: []`) запустить `bash scripts/pre-mr "$base"` на чистом кандидате. Если `pre-mr` находит дефект, исправить его и заново получить актуальные проверки и ревью по правилам репозитория; счётчик раундов не сбрасывать.
- **Совместимость процесса:** `planning:exec` требует автоматической приёмки плана до цикла ревью — не подменять её. Для живого A/B отбирать шесть задач с процессом, который допускает оба порядка.
- **Одинаковые ограничения:** CI, `revmux` и `scripts/pre-mr` обязательны в обоих вариантах. При смене `HEAD` или целевой `base` оба результата проверяются заново.

## Короткие команды записи отметок

Для каждой цели завести отдельный приватный каталог **вне проверяемого Git-дерева** (`umask 077`). Один автор на журнал: координатор пишет в `events.jsonl`, отдельный запуск `pre-mr` — в `checks.jsonl` того же каталога. Переменные `base` и `head` фиксируются из чистого `HEAD` **до** запуска проверок, а счётчик `pre_runs` ведёт сам координатор по числу запущенных `pre-mr` в каталоге с начала цели (не по числу найденных файлов логов).

```sh
umask 077
LOG_DIR="$(mktemp -d /tmp/check-order-g1-XXXXXX)"
EVENTS="$LOG_DIR/events.jsonl"
CHECKS="$LOG_DIR/checks.jsonl"
pre_runs=0

# 1. Принятие обязательства
python3 -B scripts/check_order.py stamp commitment \
  --goal g1 --pair 1 --arm A --target-branch main >> "$EVENTS"

# 2. Зафиксировать полные SHA до старта проверок
base="$(git rev-parse --verify origin/main)"
head="$(git rev-parse --verify HEAD)"

# 3. Вариант A (параллельно): координатор запускает штатную обёртку надзора за revmux
#    (не заменяя её), а второй процесс одновременно запускает шаг 4 в том же каталоге.
#    В варианте B шаг 4 запускается только после получения полного прохода в review_end.
python3 -B scripts/check_order.py stamp review_start \
  --goal g1 --round 1 --base "$base" --head "$head" \
  --task g1-review --run 01-initial >> "$EVENTS"
# В варианте A параллельный процесс pre-mr стартует здесь (до ожидания review_end):
#   pre_runs=$((pre_runs + 1))  # счётчик ведёт координатор до запуска процесса
#   ( ... шаг 4 пишет в "$CHECKS" ... ) &
# ... штатный запуск и контроль revmux, сохранение отчёта в "$LOG_DIR/review-01.json" и кода выхода в $rev_rc ...
python3 -B scripts/check_order.py stamp review_end \
  --goal g1 --round 1 --rc "$rev_rc" --report-file review-01.json >> "$EVENTS"

# 4. Метки непосредственно вокруг неизменённого scripts/pre-mr с сохранением кода выхода при set -e
#    (в варианте A выполняется параллельно с шагом 3 и пишет в "$CHECKS"; в варианте B — после pass)
python3 -B scripts/check_order.py stamp pre_start \
  --goal g1 --round 1 --attempt "$pre_runs" --base "$base" --head "$head" >> "$CHECKS"
set +e
bash scripts/pre-mr "$base" > "$LOG_DIR/pre-mr-01.txt" 2>&1
pre_rc=$?
set -e
python3 -B scripts/check_order.py stamp pre_end \
  --goal g1 --attempt "$pre_runs" --rc "$pre_rc" --log-file pre-mr-01.txt >> "$CHECKS"

# 5. На отклонённом раунде — после получения отказа и фактического освобождения файлов (wait в A)
python3 -B scripts/check_order.py stamp editable \
  --goal g1 --round 1 --pre-runs "$pre_runs" >> "$EVENTS"
python3 -B scripts/check_order.py stamp first_edit \
  --goal g1 --round 1 >> "$EVENTS"

# 6. После фактического слияния и последующей 7-суточной сверки владельца
python3 -B scripts/check_order.py stamp delivered \
  --goal g1 --base "$base" --head "$head" --merge-sha "$merge_sha" \
  --owner-wait-ms 0 --at "$merged_at" >> "$EVENTS"
python3 -B scripts/check_order.py stamp quality \
  --goal g1 --pre-mr-first-defects 0 --pre-mr-after-review-pass-defects 0 \
  --missed-7d 0 >> "$EVENTS"
```

Сборка отчёта по одной цели:

```sh
python3 -B scripts/check_order.py report "$LOG_DIR/events.jsonl" "$LOG_DIR/checks.jsonl"
```

Сборка итогового отчёта по всей выборке из шести целей (передать журналы всех шести приватных каталогов):

```sh
python3 -B scripts/check_order.py report \
  "$G1_DIR/events.jsonl" "$G1_DIR/checks.jsonl" \
  "$G2_DIR/events.jsonl" "$G2_DIR/checks.jsonl" \
  "$G3_DIR/events.jsonl" "$G3_DIR/checks.jsonl" \
  "$G4_DIR/events.jsonl" "$G4_DIR/checks.jsonl" \
  "$G5_DIR/events.jsonl" "$G5_DIR/checks.jsonl" \
  "$G6_DIR/events.jsonl" "$G6_DIR/checks.jsonl"
```

Коды выхода: `0` — корректный (в том числе неполный) отчёт; `1` — ошибка чтения журнала, небезопасный артефакт, неверная схема или конфликтующий дубль; `2` — ошибка аргументов CLI.

## Стоп-условия и решение владельца

- **Немедленная остановка пилота (`evaluation.status == "stop_triggered"`):** любой пропуск `major` или `critical` (`--missed-major`, `--missed-critical`), потеря данных (`--data-loss`) или повтор внешнего действия (`--duplicate-action`). Зафиксированный стоп-сигнал не стирается более поздними записями `quality`.
- **Условия рекомендации B (решение принимает владелец):** все 3 полные пары без нарушений протокола, снижение медианы лидтайма `>= 20%`, минимум один измеренный возврат в B и `editable_delay_ms < 60 000` (без округления) на каждом возврате в B, полные доказательства поставки и полные 7 суток наблюдения (`>= 168 ч`) после каждого слияния. При нехватке данных статус остаётся `insufficient_data`.
- Если ранний прогон регулярно находит существенные дефекты или последовательный порядок заметно замедляет чистые первые проходы, отдельно обсуждается вариант C (ранний `pre-mr` на независимом снимке с контролем нагрузки CPU/диска).

## Синтетический автономный пример

В каталоге `example/` лежат минимальные синтетические файлы одного отклонённого раунда A из критерия 2 (`example/events.jsonl`, `example/review.json`, `example/pre-mr.txt`): ревью `10:00–10:05`, полный `pre-mr` `10:00–10:17`, освобождение каталога в `10:17`, первая правка в `10:20`.

Запуск без демона, сети, Git и установленного `revmux`:

```sh
python3 -B scripts/check_order.py report docs/experiments/agent-efficiency/check-order/example/events.jsonl
```

Ожидаемые ключевые значения для цели `sample-a1`:
- `reviews[0].verdict`: `"fail"`, `reviews[0].duration_ms`: `300000` (300 с), `reviews[0].notification_wait_ms`: `2000`;
- `pre_mr_attempts[0].status`: `"passed"`, `pre_mr_attempts[0].duration_ms`: `1020000` (1020 с);
- `check_costs.calendar_check_union_ms`: `1020000` (параллельные интервалы не складываются в `1320000`);
- `rejections[0].pre_mr_blocking_ms`: `720000` (720 с), `editable_delay_ms`: `720000`, `first_edit_delay_ms`: `900000` (900 с), `under_60s`: `false`;
- `summary.evaluation.status`: `"insufficient_data"`, `delivery_permission_granted`: `false`.

Если скопировать `example/events.jsonl` и `example/pre-mr.txt` без `review.json`, анализатор завершится с кодом `0`, но отметит `reviews[0].verdict == "unconfirmed"` с причиной `artifact_missing` и `protocol.status == "unconfirmed"`, не превращая пропавший отчёт в нулевое ожидание.
