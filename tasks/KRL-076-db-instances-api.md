---
id: KRL-076
title: Управлять экземплярами БД и читать безопасную диагностику
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-076-db-instances-api.md
  - internal/api/db_instances*.go
  - internal/api/data_services.go
  - internal/server/api_routes_data.go
  - internal/server/api_db_instances*.go
  - internal/server/db_instance_handlers.go
  - internal/dbservice/instance.go
  - internal/dbservice/store.go
  - internal/database/queries/db_instances.sql
  - internal/database/gen/db_instances.sql.go
  - internal/mcpsrv/tools_data.go
  - internal/mcpsrv/db_instances*.go
  - internal/krillcli/cli/commands_data.go
  - internal/krillcli/cli/db_instances*.go
  - internal/krillcli/client/db_instances*.go
  - internal/server/krillcli_db_instances*_test.go
  - docs/internals/databases.md
  - docs/internals/agent-api/data.md
  - docs/guides/agent-api/data.md
  - skills/krill-deploy/references/data.md
  - internal/dbservice/instance*_test.go
  - internal/dbservice/instance_api*.go
  - internal/dbservice/migrate.go
  - internal/dbservice/drivers/driver.go
  - internal/docker/db_instance*.go
  - internal/docker/client.go
  - internal/docker/engine.go
  - internal/database/migrations/000071_db_instance_operations.*.sql
  - internal/database/gen/models.go
  - internal/server/db_instance_handlers_test.go
  - docs/internals/code-map.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Находить серверы организации, видеть движок, версию, размещение, состояние, потребителей и
ограниченную диагностику запуска и работы.

## Accepted access and safety contract

- Stock only. Known token levels from `read`, with live membership, may read redacted org
  inventory, consumers and coarse placement/state. Exact placement, diagnostics, creation,
  Deploy, Start, Stop and receipts require `operator`, live org admin/owner and instance admin.
  This applies to existing and new tokens; no new write rights for `write` or `provision`.
- Only internal instances with verified engine images, stable node assignment and safe specs
  may be actuated. Create is separate and exact-replay safe; generate and encrypt credentials
  on the server. No custom, public or unverified legacy mutations.
- Mutations require explicit confirmation per runbook; lifecycle calls also require the
  current revision and a request ID. Persist safe receipts; never replay an uncertain apply
  or report acceptance as runtime completion. Start/Stop only scale the existing service.
- Use the existing single stock process and shared instance reservation; one additive
  migration may store node assignments and receipts. No new background dispatcher.
  Verify grant and target after waits, preserve the data volume and single writer, and
  distinguish terminated tasks from zero desired replicas.

## Acceptance

- [x] WHEN создан внутренний экземпляр поддерживаемого движка с выбранной версией и допустимым
      узлом THEN учётные данные генерируются на сервере; повтор не создаёт второй том или
      службу, разные параметры под тем же именем дают конфликт.
- [x] WHEN отдельно запрошены Deploy, Start или Stop THEN видна разница между постановкой
      работы и итогом, Start/Stop не пересоздают спецификацию, сохраняются StopFirst и защита
      одного писателя.
- [x] WHEN идёт миграция, запуск повторён или движок неизвестен THEN нет конкурирующей
      операции и паники; диагностика различает отсутствие данных и сбой, без DSN, SQL и сырого
      вывода БД.
- [x] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [x] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/data.md` отражают права, ограничения и способ проверки.

## Checks

- На временных Postgres и Redis проверить создание, запуск, остановку и сохранность строки,
  конфликт миграции и недоступный узел; проверить перечень Valkey, DragonFly и S3.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Без удаления, новых движков, автоматического восстановления логических БД (KRL-024), смены
версии/публикации портов (KRL-077) и переноса (KRL-078). Не отдавать необработанный поток
WebSocket.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `GET O/db-servers` (панель).

`internal/server/db_instance_handlers.go:54–69` — каталог;
`internal/server/db_instance_handlers.go:223–440` — создание и действия;
`internal/server/db_instance_handlers.go:762–803` — два источника логов;
`internal/dbservice/instance.go:35–108` — ID ленты и запуск.
База `78e56cb`: первоначальная сверка исходников. Контракт и реализация сверены на
`699cdb4`. Точный локальный сценарий: `KRILL_DB_INSTANCE_FIXTURE=isolated-dind go test
-tags=integration -run '^TestDBInstancesIsolatedSwarm$' ./internal/server` с Colima env
из AGENTS и кэшированными `postgres:17`, `redis:7-alpine`; только TLS DinD выполняет
Swarm-операции. `TestDBInstancesAPI` проверяет тенантность, живые права и паритет клиентов.
Публичный кластер не использовался.
