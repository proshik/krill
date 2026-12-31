---
id: KRL-083
title: Настраивать расписания и хранение копий БД, томов и бакетов
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-083-backup-schedules-api.md
  - internal/api/backup_schedules*.go
  - internal/api/data_services.go
  - internal/server/api_routes_data.go
  - internal/server/api_routes_backups.go
  - internal/server/api_backup_schedules*.go
  - internal/api/backups.go
  - internal/server/api_diagnostics.go
  - internal/krillcli/cli/diag.go
  - internal/server/backup_handlers.go
  - internal/server/volume_backup_handlers.go
  - internal/server/bucket_backup_handlers.go
  - internal/backup/schedule.go
  - internal/backup/scheduler.go
  - cmd/krill/main.go
  - internal/backup/schedule*_test.go
  - internal/backup/schedule_control*.go
  - internal/backup/service.go
  - internal/backup/service_test.go
  - internal/backup/store.go
  - internal/backup/store_test.go
  - internal/backup/s3.go
  - internal/volume/schedule*.go
  - internal/volume/service.go
  - internal/volume/service_test.go
  - internal/volume/store.go
  - internal/volume/store_test.go
  - internal/bucketbackup/schedule*.go
  - internal/bucketbackup/service.go
  - internal/bucketbackup/service_test.go
  - internal/bucketbackup/store.go
  - internal/bucketbackup/store_test.go
  - internal/server/db_handlers.go
  - internal/server/bucket_handlers.go
  - internal/server/backup_handlers_test.go
  - internal/server/backup_ux_test.go
  - internal/server/backup_reload_test.go
  - internal/server/volume_backup_handlers_test.go
  - internal/server/bucket_handlers_test.go
  - internal/server/bucket_storage_test.go
  - internal/server/panel_navigation_test.go
  - internal/server/api_diagnostics_test.go
  - internal/database/migrations/000074_backup_schedules.*.sql
  - internal/database/gen/models.go
  - internal/database/queries/backup_schedules.sql
  - internal/database/gen/backup_schedules.sql.go
  - internal/web/templates/backup_block.templ
  - internal/web/templates/backup_block_templ.go
  - internal/web/templates/backup_list_test.go
  - internal/krillcli/cli/diag_test.go
  - internal/krillcli/client/api.go
  - internal/mcpsrv/tools.go
  - docs/guides/krill-cli.md
  - docs/internals/deploy.md
  - test/acceptance/statebackup_test.go
  - internal/database/queries/backups.sql
  - internal/database/gen/backups.sql.go
  - internal/database/queries/volume_backups.sql
  - internal/database/gen/volume_backups.sql.go
  - internal/database/queries/bucket_backups.sql
  - internal/database/gen/bucket_backups.sql.go
  - docs/guides/backups.md
  - docs/guides/buckets.md
  - internal/mcpsrv/tools_backups.go
  - internal/mcpsrv/backup_schedules*.go
  - internal/krillcli/cli/commands_backups.go
  - internal/krillcli/cli/backup_schedules*.go
  - internal/krillcli/client/backup_schedules*.go
  - internal/server/krillcli_backup_schedules*_test.go
  - docs/internals/databases.md
  - docs/internals/agent-api/backups.md
  - docs/guides/agent-api/backups.md
  - skills/krill-deploy/references/backups.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Добавлять, приостанавливать, возобновлять и удалять конфигурации трёх видов копий с явными
prefix, расписанием и retention.

## Согласованный контракт

Три вида расписаний используют общую проверку. Панель доступна admin/owner независимо от
Agent API; stock REST, MCP и HTTP CLI требуют действующий operator PAT и живые права
admin/owner организации и администратора инстанса. `off` оставляет ручной запуск,
пауза не меняет cron. Перед сохранением и снятием показывается точная область, срок
подтверждения и последствия retention; изменение проверяет ревизию. Сохранение не
запускает копирование, снятие не удаляет объекты. `pending` означает сохранённую
политику с неподтверждённой установкой расписания: перечитать квитанцию, не повторять запись.
Новая область не переиспользуется; автоматическое удаление ограничено проверенными
версиями объектов в этой области. Старые области доступны, но без автоматической очистки.

## Acceptance

- [x] WHEN указаны тип, ресурс, назначение и preset либо cron THEN общая валидация UI и API
      проверяет допустимые значения, границы префикса и запрет копирования бакета в себя;
      точный повтор создаёт одну запись и одно задание.
- [x] WHEN расписание переключено или подтверждено снятие конкретной конфигурации THEN
      применено желаемое состояние, планировщик перечитан, удаление конфигурации не удаляет
      объекты; конфликт и активный запуск различимы.
- [x] WHEN невалидно хранение, пересекаются области очистки либо изменилась ревизия THEN
      старое расписание сохранено; последствия retention видны до подтверждения, в том числе
      для ручного запуска.
- [x] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [x] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/backups.md` отражают права, ограничения и способ проверки.

## Checks

- На временном S3 проверить три вида целей, custom cron, выключение, ошибку перезагрузки и
  сохранность соседнего префикса после retention. Сравнить с существующими list/run.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Не переписывать запуск из KRL-014, не добавлять движки KRL-035 или произвольное удаление
копий. Настройка использует существующее назначение, KRL-082 не блокирует.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `POST E/databases/{dbID}/backups` (панель).

`internal/server/backup_handlers.go:51–169`,
`internal/server/volume_backup_handlers.go:44–151` и
`internal/server/bucket_backup_handlers.go:82–194` — три формы; `internal/api/backups.go:94`
и `internal/api/backups.go:233` — list/run.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
