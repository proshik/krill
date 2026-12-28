---
id: KRL-096
title: Читать сводку и временные ряды мониторинга кластера
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
touches:
  - tasks/KRL-096-cluster-monitoring-api.md
  - internal/api/monitoring*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_monitoring*.go
  - internal/server/monitoring_handlers.go
  - internal/metrics/cluster.go
  - internal/metrics/store.go
  - internal/mcpsrv/tools.go
  - internal/mcpsrv/monitoring*.go
  - internal/mcpsrv/server_test.go
  - internal/krillcli/cli/root.go
  - internal/krillcli/cli/monitoring*.go
  - internal/krillcli/client/monitoring*.go
  - internal/krillcli/client/client_drift_test.go
  - internal/server/krillcli_client_test.go
  - docs/internals/cluster.md
  - docs/internals/agent-api.md
  - docs/internals/agent-api-coverage.md
  - docs/guides/agent-api.md
  - docs/guides/krill-cli.md
  - skills/krill-deploy/SKILL.md
harness: any
reviews: {spec: 0, code: 1}
created: "2026-12-28"
---

## Goal

Отделить доступные оператору исторические CPU и память узлов и сервисов от моментального app
status.

## Acceptance

- [ ] WHEN запрошена сводка или окно 1h, 6h, 24h THEN доступны агрегаты и ограниченные ряды по
      узлам и группам сервисов с единицами, временем выборки и явной областью данных.
- [ ] WHEN ёмкость неизвестна, образец устарел, узел пропал или измерен ноль THEN эти случаи
      различимы; недопустимый интервал не расширяет выборку, кэш не отдаёт данные после отзыва
      прав.
- [ ] WHEN запрос повторён THEN он не порождает новый сбор, одинаковые выборки дают
      сопоставимые итоги; сведения о чужих арендаторах не попадают в org-ответы.
- [ ] WHEN токен не `operator` или его владелец потерял роль admin/owner организации либо
      instance admin THEN отказ до обращения к инфраструктуре, в том числе в открытой
      MCP-сессии; `write` и `provision` недостаточны.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/SKILL.md` отражают права, ограничения и способ проверки.

## Checks

- Заполнить временную БД образцами двух узлов и двух организаций, проверить пропуски и границы
  диапазона, сравнить агрегаты с monitoring/data и сводкой Projects. KRL-013 проверяет
  реальный кластер отдельно.
- На локальном изолированном сервере с тестовой PostgreSQL сравнить REST, MCP и собранный
  krill-cli, включая потерю каждой роли, отключённый API и активный ingress.
- `make test`, `taskmoor validate`.

## Limits / non-goals

Только чтение, без изменения sampler, raw SQL и новых прав у org admin. Не заменять статус
scrape метрик приложений.
Не использовать права администратора организации вместо `operator`. Не расширять список
разрешений активного ingress. Не возвращать и не журналировать секреты.

## Context

`internal/server/monitoring_handlers.go:75` и
`internal/server/monitoring_handlers.go:268–321` — данные и интервалы;
`internal/server/org_handlers.go:218` — сводка; `internal/api/apps.go:84–92` — диагностика
приложения.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
