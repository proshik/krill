---
id: KRL-099
title: Настраивать Telegram-уведомления и проверять сводку организации
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-099-notification-controls-api.md
  - internal/api/notifications*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_routes_operations.go
  - internal/server/api_notifications*.go
  - internal/server/api_coverage_test.go
  - internal/server/notification_handlers.go
  - internal/server/notification_handlers_test.go
  - internal/server/notification_race_test.go
  - internal/server/notification_cooldown_test.go
  - internal/server/notification_proxy_test.go
  - internal/server/digest_preview_test.go
  - internal/database/migrations/000072_notifications_controls.*.sql
  - internal/database/gen/models.go
  - cmd/krill/main.go
  - internal/notify/digest_render.go
  - internal/notify/notify.go
  - internal/notify/telegram.go
  - internal/notify/proxy.go
  - internal/notify/telegram_test.go
  - internal/notify/digest_render_test.go
  - internal/notify/notifications*.go
  - internal/web/templates/notifications.templ
  - internal/web/templates/notifications_test.go
  - internal/web/templates/notifications_templ.go
  - internal/web/i18n/en.go
  - internal/web/i18n/ru.go
  - test/acceptance/statebackup_test.go
  - docs/internals/code-map.md
  - internal/notify/digest.go
  - internal/notify/store.go
  - internal/database/queries/notifications.sql
  - internal/database/gen/notifications.sql.go
  - docs/guides/notifications.md
  - docs/internals/security.md
  - internal/mcpsrv/tools_operations.go
  - internal/mcpsrv/notifications*.go
  - internal/krillcli/cli/commands_operations.go
  - internal/krillcli/cli/notifications*.go
  - internal/krillcli/client/notifications*.go
  - internal/server/krillcli_notifications*_test.go
  - docs/internals/operations.md
  - docs/internals/agent-api/monitoring.md
  - docs/guides/agent-api/monitoring.md
  - skills/krill-deploy/references/monitoring.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Сохранить разделение обычных событий и операторских данных при управлении каналом без
браузера.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Согласованный контракт

Старые токены остаются действующими, новых уровней и scope нет. Обычное чтение и
безопасный preview требуют живого org admin/owner; новые API-записи и
инфраструктура — `operator` с обеими живыми ролями. MCP не получает
инфраструктуру, реквизиты, частный preview, подтверждение или квитанцию. Панель
работает по cookie и CSRF независимо от Agent API; узлы требуют instance admin.

Защищённая ротация принимает только полную пару, сохраняет пороги и сбрасывает
infra одним сохранением. Обычная правка пары не касается. Ручное подтверждение
HTTPS привязано к актёру, проверенному адресу, ревизии и неизменному тексту. Общий
лимит и квитанция действуют для панели и API; неизвестный результат не повторяют
автоматически. Активный ingress не расширен.

## Acceptance

- [x] WHEN действующий администратор с согласованным доступом сохраняет канал THEN
      настраиваются состояние, deploy failure/success, backup, health, язык, время и зона
      digest; токен вводится вне модели, его пропуск не стирает и не перенаправляет его.
- [x] WHEN клиент запрашивает или меняет инфраструктурные события, пороги диска/памяти либо
      сводку с узлами THEN нужен operator и обе живые роли; обычная правка не стирает эти поля
      и не меняет адресата операторских данных.
- [x] WHEN запрошены preview, тест или отправка digest сейчас THEN просмотр ничего не
      отправляет; фактическая отправка требует явного подтверждения получателя и содержания,
      лимита и защиты от дублей после потери ответа.
- [x] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [x] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/monitoring.md` отражают права, ограничения и способ проверки.

## Checks

- На временном приёмнике Telegram API проверить состав сообщений для двух ролей, неверную
  зону, устаревшую ревизию, повтор и таймаут. Не отправлять в реальные чаты.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Не менять транспорт, прокси, Link (KRL-003) или типы каналов (KRL-026, KRL-027, KRL-045).
Не заменять
KRL-021. Не показывать bot token и закрытые идентификаторы.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `GET O/notifications` (панель).

`internal/server/notification_handlers.go:32–88` — форма и preview;
`internal/server/notification_handlers.go:155–220` — события и пороги;
`internal/server/notification_handlers.go:288–363` — две отправки и лимит.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
