---
id: KRL-097
title: Настраивать и проверять агент наблюдаемости и сборщик приложений
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-097-observability-controls-api.md
  - internal/api/observability*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_routes_operations.go
  - internal/server/api_observability*.go
  - internal/server/observability_handlers.go
  - internal/observability/settings.go
  - internal/observability/check.go
  - internal/observability/reconciler.go
  - docs/guides/observability.md
  - internal/mcpsrv/tools_operations.go
  - internal/mcpsrv/observability*.go
  - internal/krillcli/cli/commands_operations.go
  - internal/krillcli/cli/observability*.go
  - internal/krillcli/client/observability*.go
  - internal/server/krillcli_observability*_test.go
  - docs/internals/operations.md
  - docs/internals/agent-api/monitoring.md
  - docs/guides/agent-api/monitoring.md
  - skills/krill-deploy/references/monitoring.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Управлять сохранёнными целями Prometheus remote write и Loki, показывать состояние Alloy и
охват узлов.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN оператор читает статус THEN различимы желаемое состояние, фактические реплики
      агента и коллектора, отсутствующие узлы, занятость и безопасная категория ошибки.
- [ ] WHEN подтверждены изменения получателей метрик или логов THEN новые credentials
      поступают по защищённому каналу, пропуск не стирает пароль и не переносит его на другой
      хост; включённая конфигурация согласуется отдельно от сохранения.
- [ ] WHEN выполнена проверка или повторное включение/отключение THEN проверяются только
      сохранённые цели с таймаутом, отказ проверки не является скрытым переключателем; нет
      второго сервиса или утечки через ошибку.
- [ ] WHEN токен не `operator` или его владелец потерял роль admin/owner организации либо
      instance admin THEN отказ до обращения к инфраструктуре, в том числе в открытой
      MCP-сессии; `write` и `provision` недостаточны.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/monitoring.md` отражают права, ограничения и способ проверки.

## Checks

- На одноразовом Alloy и локальных приёмниках проверить приём синтетических данных, частичное
  покрытие, запрещённый адрес, смену хоста, паузу и несчитываемый пароль. Одного alloy
  validate недостаточно.
- На локальном изолированном сервере с тестовой PostgreSQL сравнить REST, MCP и собранный
  krill-cli, включая потерю каждой роли, отключённый API и активный ingress.
- `make test`, `taskmoor validate`.

## Limits / non-goals

Не давать произвольный конфиг, probe URL, экспорт пользовательских логов агенту или
управление трассировками KRL-032. Внешняя отправка только по отдельному согласию; KRL-013 не
заменяется.
Не использовать права администратора организации вместо `operator`. Не расширять список
разрешений активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `GET O/observability` (панель).

`internal/server/observability_handlers.go:43–63` — статус;
`internal/server/observability_handlers.go:96–134` — сохранение и reconcile;
`internal/server/observability_handlers.go:153–204` — управление и проверка.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
