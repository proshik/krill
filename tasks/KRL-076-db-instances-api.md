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

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN создан внутренний экземпляр поддерживаемого движка с выбранной версией и допустимым
      узлом THEN учётные данные генерируются на сервере; повтор не создаёт второй том или
      службу, разные параметры под тем же именем дают конфликт.
- [ ] WHEN отдельно запрошены Deploy, Start или Stop THEN видна разница между постановкой
      работы и итогом, Start/Stop не пересоздают спецификацию, сохраняются StopFirst и защита
      одного писателя.
- [ ] WHEN идёт миграция, запуск повторён или движок неизвестен THEN нет конкурирующей
      операции и паники; диагностика различает отсутствие данных и сбой, без DSN, SQL и сырого
      вывода БД.
- [ ] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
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
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
