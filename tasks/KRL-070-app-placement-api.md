---
id: KRL-070
title: Выбирать размещение приложения и проверять применение меток Swarm
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
touches:
  - tasks/KRL-070-app-placement-api.md
  - internal/api/placement*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_placement*.go
  - internal/server/api_handlers.go
  - internal/server/api_handlers_test.go
  - internal/server/app_handlers.go
  - internal/server/volume_handlers.go
  - internal/api/config.go
  - docs/internals/deploy.md
  - internal/database/queries/applications.sql
  - internal/database/gen/applications.sql.go
  - internal/database/gen/querier.go
  - internal/mcpsrv/tools.go
  - internal/mcpsrv/placement*.go
  - internal/mcpsrv/server_test.go
  - internal/krillcli/cli/root.go
  - internal/krillcli/cli/placement*.go
  - internal/krillcli/client/placement*.go
  - internal/krillcli/client/client_drift_test.go
  - internal/server/krillcli_client_test.go
  - docs/internals/cluster.md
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

Сохранить any, pin или global с явным набором узлов и показать отдельно результат
согласования меток.

До реализации зафиксировать с владельцем минимальный уровень каждой операции и последствия
для ранее выданных токенов.

## Acceptance

- [ ] WHEN выбраны живые узлы THEN доступны безопасные идентификаторы для выбора, настройка и
      метки krill.place относятся только к этому приложению; global не выдаётся за
      фиксированное число реплик.
- [ ] WHEN список устарел, пуст для pin/global, узлы недоступны или any несовместим с
      владельцем тома на кластере THEN нет тихого расширения до всех узлов; ответ объясняет
      отказ или явно перечисляет исключённые узлы.
- [ ] WHEN часть меток не обновилась THEN видны сохранённый выбор и частичный результат;
      повтор с актуальной ревизией чинит метки под AppPlacement, без автоматического деплоя.
- [ ] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/SKILL.md` отражают права, ограничения и способ проверки.

## Checks

- На одноразовом Swarm сверить метки до и после смены режима, пропавший узел, том с owner,
  ошибку записи метки и гонку с UI.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Без SSH, адресов и общей инвентаризации узлов (KRL-093). Не обходить ограничения локальных
образов, если появится KRL-025.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

`internal/server/app_handlers.go:266–376` — фильтр и метки;
`internal/server/volume_handlers.go:115–130` — обратная проверка;
`internal/api/config.go:63–66` — имена.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
