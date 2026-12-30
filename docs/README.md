# Документация Artel

Актуальная документация относится к **Artel v3 (`v0.8.2+`, схема SQLite v47)**. Исторические материалы v1/v2 сохранены в истории Git.

| Задача | С чего начать |
| --- | --- |
| Понять продукт и роль владельца | [Artel и закрытый пилот](../PRODUCT.md) · [История изменений](../CHANGELOG.md) |
| Посмотреть целевую архитектуру и канбан в TUI | [Целевая архитектура](architecture/target.md) · [Канбан в TUI](tui.md) |
| Посмотреть будущий WebUI владельца | [Макеты, сценарии и критерии приёмки](webui/README.md) · [Локальный HTML-прототип](webui/artel.html) |
| Разобраться в очереди, ролях, `review_flow_v1`, схеме v47 и восстановлении | [Архитектура Artel v3](architecture/README.md) · [Нумерация `#N` и хелперы v46–v47](development.md#build-and-run) |
| Собрать сервис и запустить изолированный экземпляр | [Инструменты и проверки](development.md#toolchain-and-gates) · [Запуск демона и CLI](development.md#isolated-cli-example) |
| Подключить проект, проверить готовность и убрать влитые worktree | [Настройка через `artelctl init`](development.md#guided-setup-and-attachment-with-artelctl-init) · [Профили ACP и `readiness`](development.md#autonomous-requests-through-acp) · [Предпроверка `preflight` и очистка `worktrees`](development.md#non-executing-preflight-and-confirmed-merged-worktree-cleanup-projects-preflight-projects-worktrees) |
| Подать запрос, задать приёмочные проверки и продолжить от проверенного SHA | [Карточки, канал, решения и восстановление](development.md#submit-follow-and-recover-a-request) · [Приёмочные проверки (`checks`, `run-checks`, `waive-check`)](development.md#pre-close-required-acceptance-checks-requests-checks-run-checks-waive-check) · [Продолжения (`follow-up`, `chain`)](development.md#follow-up-requests-from-verified-resultrevision-requests-follow-up-requests-chain) |
| Сохранить план запроса и посмотреть изменения | [Права ролей, версии и примеры CLI](development.md#versioned-shared-request-plan-epic-14) |
| Слушать события и получать пассивные уведомления (`agterm`) | [SSE-события (`requests events\|watch`)](development.md#event-replay-and-live-sse-requests-events-requests-watch) · [Пассивные уведомления `agterm` (`notify_only`) и `notifications details`](development.md#first-run-passive-agterm-notify-only-setup-detail-lookup-and-confirmation) |
| Смотреть метрики, поток задач и статистику агентов | [Бизнес-метрики и `stats flow`](metrics.md) · [Примеры `artelctl stats`](development.md#business-metrics-and-live-monitoring) · [Учёт потока (`artelctl flow`)](development.md#flow-metrics-and-delivery-accounting-v37-isolated-cli) |
| Провести офлайн-анализ эффективности и пилотов | [Офлайн-утилита `artel-efficiency`](development.md#offline-agent-efficiency-analysis-epic-12) · [Протокол `check-order`](experiments/agent-efficiency/check-order/README.md) · [Протокол `token-utility`](experiments/agent-efficiency/token-utility/README.md) |
| Подключить ранее запущенный Pi вручную | [Настройка наблюдения](development.md#opt-in-observer-operations) · [Доставка сообщений](development.md#opt-in-delivery-owner-commission-to-one-bound-pi-session) |
| Найти реализацию или проверить контракт | [Компоненты и инварианты](development.md#implementation-map-and-invariants) · [HTTP API владельца](../api/openapi.yaml) |
| Посмотреть будущие планы и архив завершённых этапов v3 | [Дорожная карта](roadmap.md) · [Открытые направления](plans/README.md) · [Завершённые планы v3](plans/completed/README.md) |

В экспериментах v3 сохранены [первый обмен через ACP](experiments/acp-first-request/README.md) и [отчёты по эффективности агентов](experiments/agent-efficiency/README.md).
