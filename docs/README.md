# Документация Artel

| Задача | С чего начать |
| --- | --- |
| Понять продукт и роль владельца | [Artel и закрытый пилот](../PRODUCT.md) |
| Посмотреть целевую архитектуру и канбан задач | [Целевая архитектура](architecture/target.md) · [Канбан в TUI](tui.md) · [План Request-first](plans/completed/20261224-request-first.md) |
| Посмотреть будущий WebUI владельца | [Макеты, сценарии и критерии приёмки](webui/README.md) · [Локальный HTML-прототип](webui/artel.html) |
| Разобраться в очереди, ролях, миграции v35 и восстановлении | [Архитектура Artel v3](architecture/README.md) |
| Собрать сервис и запустить изолированный экземпляр | [Инструменты и проверки](development.md#toolchain-and-gates) · [Запуск демона и CLI](development.md#isolated-cli-example) |
| Подключить проект, подать запрос и следить за работой | [Настройка через `artelctl init`](development.md#guided-setup-and-attachment-with-artelctl-init) · [Настройка ACP](development.md#autonomous-requests-through-acp) · [Карточки, канал, решения и восстановление](development.md#submit-follow-and-recover-a-request) |
| Сохранить план запроса и посмотреть изменения | [Права ролей, версии и примеры CLI](development.md#versioned-shared-request-plan-epic-14) |
| Слушать события и получать пассивные уведомления (`agterm`) | [SSE-события (`requests events\|watch`)](development.md#event-replay-and-live-sse-requests-events-requests-watch) · [Пассивные уведомления `agterm` (`notify_only`) и `notifications details`](development.md#first-run-passive-agterm-notify-only-setup-detail-lookup-and-confirmation) |
| Смотреть метрики, живую очередь и статистику агентов | [Бизнес-метрики и API/CLI](metrics.md) · [Примеры `artelctl stats`](development.md#business-metrics-and-live-monitoring) |
| Провести офлайн-анализ эффективности по сохранённым отчётам | [Офлайн-утилита `artel-efficiency`](development.md#offline-agent-efficiency-analysis-epic-12) · [Отчёт по четырём запросам пилота (эпик 12)](experiments/agent-efficiency/README.md) |
| Подключить ранее запущенный Pi вручную | [Настройка наблюдения](development.md#opt-in-observer-operations) · [Доставка сообщений](development.md#opt-in-delivery-owner-commission-to-one-bound-pi-session) |
| Найти реализацию или проверить контракт | [Компоненты и инварианты](development.md#implementation-map-and-invariants) · [HTTP API владельца](../api/openapi.yaml) |
| Посмотреть, что уже проверено и что дальше | [Дорожная карта](roadmap.md) · [Открытые планы](plans/README.md) · [Завершённые планы](plans/completed/README.md) |

[Скриншоты v2](screenshots/README.md) сохраняют историю интерфейса. В экспериментах описан [первый обмен через ACP](experiments/acp-first-request/README.md).
