---
id: KRL-069
title: Сохранять лимиты CPU и памяти, реплики и политику перезапуска приложения
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
touches:
  - tasks/KRL-069-app-resources-api.md
  - internal/api/resources*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_resources*.go
  - internal/server/api_handlers.go
  - internal/server/api_handlers_test.go
  - internal/server/app_handlers.go
  - internal/api/config.go
  - internal/deploy/applied.go
  - internal/database/queries/applications.sql
  - internal/database/gen/applications.sql.go
  - internal/database/gen/querier.go
  - internal/mcpsrv/tools.go
  - internal/mcpsrv/resources*.go
  - internal/mcpsrv/server_test.go
  - internal/krillcli/cli/root.go
  - internal/krillcli/cli/resources*.go
  - internal/krillcli/client/resources*.go
  - internal/krillcli/client/client_drift_test.go
  - internal/server/krillcli_client_test.go
  - docs/internals/deploy.md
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

Менять только ресурсную часть Advanced и различать явное значение, наследование и
фактический лимит.

До реализации зафиксировать с владельцем минимальный уровень каждой операции и последствия
для ранее выданных токенов.

## Acceptance

- [ ] WHEN администратор задаёт CPU, RAM, 1–20 реплик, restart condition и число попыток THEN
      повторное чтение показывает нормализованные значения и pending, а Swarm до отдельного
      применения не меняется.
- [ ] WHEN лимит сброшен THEN виден источник default или none по правилам деплоя; соседние
      поля, в том числе скрытые команды и healthcheck, сохранены.
- [ ] WHEN реплик 0 или 21, попытки отрицательны или вне int32, условие не
      any/on-failure/none, лимит неверен либо ревизия устарела THEN отказ атомарный, без
      потери параллельной правки UI; повтор текущего состояния не создаёт деплой.
- [ ] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/SKILL.md` отражают права, ограничения и способ проверки.

## Checks

- Задать лимиты, сбросить один, сравнить config и фактический ServiceSpec до и после
  отдельного Apply; столкнуть две записи.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Не менять глобальные defaults, build caps, команды и placement. KRL-060 отвечает за другие
поля этой же формы, KRL-058 — за применение.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

`internal/server/app_handlers.go:1014–1088` — запись формы целиком;
`internal/api/config.go:55–66` — чтение; `internal/database/queries/applications.sql:55` —
общий UPDATE.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
