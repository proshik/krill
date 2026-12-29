---
id: KRL-092
title: Управлять реестрами, Git-учётными данными и привязками источников
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-092-source-credentials-api.md
  - internal/api/source_credentials*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_routes_apps.go
  - internal/server/api_handlers.go
  - internal/server/api_handlers_test.go
  - internal/server/api_source_credentials*.go
  - internal/database/queries/applications.sql
  - internal/database/gen/applications.sql.go
  - internal/server/registry_handlers.go
  - internal/server/git_credential_handlers.go
  - internal/server/app_handlers.go
  - internal/deploy/store.go
  - internal/api/config.go
  - internal/database/queries/registries.sql
  - internal/database/gen/registries.sql.go
  - internal/database/queries/git_credentials.sql
  - internal/database/gen/git_credentials.sql.go
  - docs/guides/registries.md
  - internal/mcpsrv/tools_apps.go
  - internal/mcpsrv/source_credentials*.go
  - internal/krillcli/cli/commands_apps.go
  - internal/krillcli/cli/source_credentials*.go
  - internal/krillcli/client/source_credentials*.go
  - internal/server/krillcli_source_credentials*_test.go
  - docs/internals/deploy.md
  - docs/internals/agent-api/apps.md
  - docs/guides/agent-api/apps.md
  - skills/krill-deploy/references/apps.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Выбирать разрешённые источники по имени и хосту, проверять теги и назначать существующему
приложению нужную ссылку.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN запрошены реестры, Git credentials или теги THEN выдаются только разрешённые
      метаданные и теги выбранного репозитория; недоступность отличается от пустого списка,
      нет обхода egress и проверки хоста.
- [ ] WHEN владелец подготовил пароль реестра или PAT по защищённому каналу THEN
      подтверждённое создание проверяет вход, сохраняет секрет через secret.Enc; повтор не
      заменяет его. Удаление запрещено для используемой записи и без подтверждения ревизии.
- [ ] WHEN привязка задана или явно снята THEN тип источника и нормализованный хост сверены до
      обращения к сети и повторно при deploy; гонка смены источника или чужой ID не передают
      секрет и не портят привязку.
- [ ] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/apps.md` отражают права, ограничения и способ проверки.

## Checks

- На локальных HTTPS Git и registry проверить правильный и соседний хосты, невосстановимый
  секрет, повтор, использование одновременно с удалением и отсутствие маркера в логах сборки.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Не отдавать пароль, PAT и заголовки модели. Без SSH deploy keys (KRL-041), GitHub App
(KRL-040), смены исходников KRL-071 или внешней публикации. Без защищённого канала разрешать
только существующие ссылки.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `GET A/tags` (панель).

`internal/server/registry_handlers.go:35–139` и
`internal/server/git_credential_handlers.go:15–88` — хранение;
`internal/server/app_handlers.go:146–204` — ссылки;
`internal/server/app_handlers.go:795–816` — теги.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
