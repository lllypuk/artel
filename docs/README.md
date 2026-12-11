# Документация Artel

| Задача | С чего начать |
| --- | --- |
| Понять продукт и роль владельца | [Artel и закрытый пилот](../PRODUCT.md) |
| Собрать сервис и запустить изолированный экземпляр | [Инструменты и проверки](development.md#toolchain-and-gates) · [Запуск демона и CLI](development.md#isolated-cli-example) |
| Подать запрос и следить за работой | [Настройка ACP](development.md#autonomous-requests-through-acp) · [Карточки, канал, решения и восстановление](development.md#submit-follow-and-recover-a-request) |
| Подключить ранее запущенный Pi вручную | [Настройка наблюдения](development.md#opt-in-observer-operations) · [Доставка сообщений](development.md#opt-in-delivery-owner-commission-to-one-bound-pi-session) |
| Найти реализацию или проверить контракт | [Компоненты и инварианты](development.md#implementation-map-and-invariants) · [HTTP API владельца](../api/openapi.yaml) |
| Посмотреть, что уже проверено и что дальше | [Дорожная карта](roadmap.md) · [Завершённые планы](plans/completed/README.md) |

Архитектурные предложения v2 в `architecture/`, материалы Qt в `design/` и [скриншоты](screenshots/README.md) сохраняют историю предыдущей версии. Каталог `experiments/` содержит результаты конкретных проверок, включая [первый обмен через ACP](experiments/acp-first-request/README.md).
