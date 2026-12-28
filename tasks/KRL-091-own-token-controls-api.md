---
id: KRL-091
title: Проверять и отзывать собственные токены без выдачи новых
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-091-own-token-controls-api.md
  - internal/api/token_controls*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_token_controls*.go
  - internal/server/api_token_handlers.go
  - internal/server/api_middleware.go
  - internal/api/identity.go
  - internal/api/token.go
  - internal/database/queries/api_tokens.sql
  - internal/database/gen/api_tokens.sql.go
  - internal/database/gen/querier.go
  - internal/mcpsrv/tools.go
  - internal/mcpsrv/token_controls*.go
  - internal/mcpsrv/server_test.go
  - internal/krillcli/cli/root.go
  - internal/krillcli/cli/token_controls*.go
  - internal/krillcli/client/token_controls*.go
  - internal/krillcli/client/client_drift_test.go
  - internal/server/krillcli_client_test.go
  - docs/internals/security.md
  - docs/internals/agent-api.md
  - docs/internals/agent-api-coverage.md
  - docs/guides/agent-api.md
  - docs/guides/krill-cli.md
  - skills/krill-deploy/SKILL.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Ограничить операции жизненным циклом своего доступа в текущей организации без получения
дополнительной власти.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN владелец согласовал область обзора и отзыва THEN возвращаются только разрешённые
      метаданные собственных токенов этой организации, срок, уровень и последнее
      использование, без токена, хеша и префикса.
- [ ] WHEN подтверждён отзыв точного разрешённого токена THEN следующий запрос и открытая
      MCP-сессия отвергаются, повтор не затрагивает другие записи; для самоотзыва явно описана
      потеря доступа.
- [ ] WHEN цель другого пользователя, организации, более сильного уровня или вне
      согласованного допуска THEN ничего не отозвано и нет утечки существования цели; старый
      read/write/provision не получает управление соседними токенами.
- [ ] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/SKILL.md` отражают права, ограничения и способ проверки.

## Checks

- Проверить матрицу уровней, удаление членства, истечение срока, потерю ответа и повтор с уже
  недействительным токеном на реальном middleware с временной БД.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

До допуска владельцем возможен только обзор собственной сессии. Без выпуска, продления,
ротации, показа секретов и обхода UI bootstrap. Удаление локального контекста остаётся
локальным (KRL-015).
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

`internal/server/api_token_handlers.go:74–96` и
`internal/server/api_token_handlers.go:173–195` — личные токены;
`internal/server/server.go:493–494` и `internal/server/server.go:566` — разные права;
`internal/api/apps.go:19–26` — whoami.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
