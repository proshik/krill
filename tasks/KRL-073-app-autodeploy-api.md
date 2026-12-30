---
id: KRL-073
title: Управлять автоматическим деплоем и безопасной сменой секрета webhook
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-073-app-autodeploy-api.md
  - internal/api/autodeploy*.go
  - internal/server/api_routes_apps.go
  - internal/server/api_autodeploy*.go
  - internal/server/api_handlers.go
  - internal/server/api_handlers_test.go
  - internal/server/webhook_handlers.go
  - internal/server/webhook_admin_test.go
  - internal/server/webhook_handlers_test.go
  - internal/server/panel_navigation_test.go
  - internal/server/app_handlers.go
  - internal/web/templates/app_detail.templ
  - internal/web/templates/app_detail_templ.go
  - internal/web/templates/app_settings.templ
  - internal/web/templates/app_settings_templ.go
  - docs/guides/agent-api.md
  - docs/guides/deployments.md
  - internal/database/queries/applications.sql
  - internal/database/gen/applications.sql.go
  - internal/mcpsrv/tools_apps.go
  - internal/mcpsrv/autodeploy*.go
  - internal/krillcli/cli/commands_apps.go
  - internal/krillcli/cli/autodeploy*.go
  - internal/krillcli/client/autodeploy*.go
  - internal/server/krillcli_autodeploy*_test.go
  - docs/internals/deploy.md
  - docs/internals/agent-api/apps.md
  - docs/guides/agent-api/apps.md
  - skills/krill-deploy/references/apps.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Проверять состояние GitHub push или CI deploy hook, включать и отключать нужный механизм без
раскрытия секрета.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

Согласовано: состояние читает действующий PAT с живым членством. Привязанный hook включает и
выключает `operator` с живыми org admin/owner и instance admin; `write`/`provision` не получают
новых записей. Требуются точные kind, желаемое состояние, ревизия и подтверждение. Секрет
устанавливает или заменяет только org owner, при выключенном hook и включённом шифровании:
через HTTPS-форму с cookie/CSRF либо лично через защищённый CLI и write-only TLS REST (там также
обязателен `operator`). MCP, ответы и HTML не выдают секрет. Передача получателю ручная; Krill
не настраивает GitHub/CI. Повтор со старой ревизией не меняет состояние; неопределённый ответ
требует перечитать состояние, а не повторять запись. CI принимает документированный Bearer,
не голый токен. При устаревании снимка во время допуска остаётся `503 + Retry-After`.

## Acceptance

- [x] WHEN передано желаемое состояние THEN повтор не меняет секрет; отключённый hook не
      принимает события, повторное включение не требует новой привязки.
- [x] WHEN владелец подтвердил смену и подготовил защищённую передачу получателю вне агента
      THEN старый секрет перестаёт работать, повтор с прежней ревизией не генерирует
      следующий; при отсутствии канала выпуск и смена запрещены.
- [x] WHEN подпись, тип приложения, ветка или тег неверны THEN результат совпадает с правилами
      соответствующего внешнего hook, лишний деплой не появляется.
- [x] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [x] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/apps.md` отражают права, ограничения и способ проверки.

На базе с KRL-099 проверены паритет, матрица и общий ingress fence панели при выключенном API.
Изолированные проверки используют loopback, временную PostgreSQL, Chromium и синтетические
учётные данные; настоящий Swarm и внешние получатели не использовались.

## Checks

- Послать подписанные синтетические события обоих типов на локальный сервер до и после
  отключения и смены, сверить число заданий и маскирование.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Без публикации в GitHub или CI, без показа URL с секретом, обхода проверки подписи и
реализации KRL-040. Не смешивать с Link webhook из KRL-061.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `POST A/autodeploy/enable` (панель).

`internal/server/webhook_handlers.go:50–104` — GitHub;
`internal/server/webhook_handlers.go:109–164` — создание, сохранение и смена секрета, deploy
hook; `internal/server/server.go:648–650` — управление.
Сверено по исходникам при переносе регистраций, живой сценарий не проверен.
