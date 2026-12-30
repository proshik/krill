---
id: KRL-082
title: Управлять назначениями S3 для резервных копий организации
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-082-backup-destinations-api.md
  - internal/api/destinations*.go
  - internal/api/data_services.go
  - internal/server/api_routes_data.go
  - internal/server/api_routes_backups.go
  - internal/server/api_destinations*.go
  - internal/api/backups.go
  - internal/server/api_diagnostics.go
  - internal/krillcli/cli/diag.go
  - internal/server/destination_handlers.go
  - internal/server/destination_handlers_test.go
  - internal/server/backup_ux_test.go
  - internal/server/bucket_handlers_test.go
  - internal/web/templates/destinations.templ
  - internal/web/templates/destinations_templ.go
  - internal/web/templates/backup_block.templ
  - internal/web/templates/backup_block_templ.go
  - internal/backup/store.go
  - internal/volume/store.go
  - internal/bucketbackup/store.go
  - internal/backup/destinations*_test.go
  - internal/backup/s3.go
  - internal/database/queries/destinations.sql
  - internal/database/gen/destinations.sql.go
  - docs/guides/backups.md
  - internal/mcpsrv/tools_backups.go
  - internal/mcpsrv/destinations*.go
  - internal/krillcli/cli/commands_backups.go
  - internal/krillcli/cli/destinations*.go
  - internal/krillcli/client/destinations*.go
  - internal/server/krillcli_destinations*_test.go
  - docs/internals/databases.md
  - docs/internals/agent-api/backups.md
  - docs/guides/agent-api/backups.md
  - skills/krill-deploy/references/backups.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Выбирать хранилище по безопасным метаданным и создавать проверенное назначение, не раскрывая
ключей или URL с учётными данными.

Согласованный контракт: stock-чтение с `read` и живым членством. Подготовка и удаление —
`operator` с текущими обеими ролями; ввод пары лично владельцем организации через
защищённый HTTPS REST из CLI, не через MCP. Существующая cookie-панель сохраняет роли
admin/owner и штатный канал (защищать TLS или доверенным туннелем). Только `HeadBucket`,
без операций над объектами. Повтор не заменяет пару; после неопределённого исхода
перечитать имя и ID, а не повторять автоматически.

## Acceptance

- [x] WHEN владелец проверил нормализованные имя, endpoint, регион и бакет и ввёл пару
      в защищённом CLI (или admin/owner отправил штатную форму панели) THEN общая
      проверка HeadBucket предшествует сохранению с обязательным шифрованием, а чтение
      показывает безопасную проекцию готовности и зависимостей.
- [x] WHEN назначение используется расписанием БД, тома или бакета THEN удаление запрещено
      даже при гонке; свободное снимается только с подтверждением ID и ревизии, без удаления
      объектов S3.
- [x] WHEN проверка адреса запрещена, таймаут или повтор с другими параметрами THEN нет
      записи, сетевого обхода или выдачи ошибки SDK с ключами; точный повтор не плодит
      дубликаты.
- [x] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [x] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/backups.md` отражают права, ограничения и способ проверки.

## Checks

- Проверить на временном S3 правильный и недоступный бакет, запрещённое перенаправление,
  параллельное назначение расписания и отсутствие ключей в CLI, MCP и аудите.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Не менять глобальную политику egress. Не давать произвольную сетевую пробу, не передавать
ключи модели. Не смешивать со state backup (KRL-086).
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `GET O/destinations` (панель).

`internal/server/destination_handlers.go:14–124` — список, проверка и удаление;
`internal/api/backups.go:45–51` — только имя назначения у расписания.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
