---
id: KRL-098
title: Настраивать метрики приложения и читать состояние сбора
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-098-app-metrics-api.md
  - internal/api/app_metrics*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_app_metrics*.go
  - internal/server/api_handlers.go
  - internal/server/api_handlers_test.go
  - internal/server/metrics_handlers.go
  - internal/server/metrics_status.go
  - internal/appmetrics/appmetrics.go
  - internal/observability/apps_status.go
  - internal/database/queries/app_metrics.sql
  - internal/database/gen/app_metrics.sql.go
  - internal/database/gen/querier.go
  - docs/guides/metrics.md
  - docs/internals/networking.md
  - internal/mcpsrv/tools.go
  - internal/mcpsrv/app_metrics*.go
  - internal/mcpsrv/server_test.go
  - internal/krillcli/cli/root.go
  - internal/krillcli/cli/app_metrics*.go
  - internal/krillcli/client/app_metrics*.go
  - internal/krillcli/client/client_drift_test.go
  - internal/server/krillcli_client_test.go
  - docs/internals/operations.md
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

Отделить управление точками сбора конкретного приложения от глобальной настройки Alloy и от
вывода CPU и памяти.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN заданы job, port и path либо подтверждено удаление endpoint THEN работают проверка
      пути, пересечений с опубликованным портом и защита публичного маршрута, отдельно видны
      итог sync и статус scrape.
- [ ] WHEN выбраны enable/disable или имя env для токена THEN проверены конфликты с литералами
      и ссылками, видно, что требует применения; повтор не меняет ключ и не создаёт дубликат.
- [ ] WHEN подтверждена ротация для текущего поколения THEN создан один новый токен без выдачи
      значения; устаревший запрос не вращает повторно, stopped, недоступный collector и
      неуспешный scrape различаются.
- [ ] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/SKILL.md` отражают права, ограничения и способ проверки.

## Checks

- На локальных Alloy, Traefik и тестовом endpoint проверить коллизии портов/переменных, отказ
  без токена, скрытие пути с параметрами, смену ключа и остановку. Не заменять KRL-018.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Не менять глобальные цели и не показывать bearer либо ответы endpoint. Без ослабления
маршрута при ошибке обновления меток.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

`internal/server/metrics_handlers.go:27–63` — конфликты;
`internal/server/metrics_handlers.go:131–247` — endpoint, env и ротация;
`internal/server/metrics_status.go:19–95` — статус.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
