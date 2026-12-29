---
id: KRL-085
title: Восстанавливать проверенный снимок в новый пустой бакет
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-085-bucket-restore-api.md
  - internal/api/bucket_restore*.go
  - internal/api/data_services.go
  - internal/server/api_routes_data.go
  - internal/server/api_routes_backups.go
  - internal/server/api_bucket_restore*.go
  - internal/api/backups.go
  - internal/server/api_diagnostics.go
  - internal/krillcli/cli/diag.go
  - internal/server/bucket_backup_handlers.go
  - internal/server/bucket_handlers.go
  - internal/bucketbackup/service.go
  - internal/bucketbackup/store.go
  - docs/guides/buckets.md
  - internal/mcpsrv/tools_backups.go
  - internal/mcpsrv/bucket_restore*.go
  - internal/krillcli/cli/commands_backups.go
  - internal/krillcli/cli/bucket_restore*.go
  - internal/krillcli/client/bucket_restore*.go
  - internal/server/krillcli_bucket_restore*_test.go
  - docs/internals/databases.md
  - docs/internals/agent-api/backups.md
  - docs/guides/agent-api/backups.md
  - skills/krill-deploy/references/backups.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Показывать пригодные снимки и запускать восстановление в отдельную цель без замены источника
и переключения приложений.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN выбран снимок своей конфигурации THEN показаны только завершённые снимки с
      manifest, цель ограничена тем же сервером и окружением; неизвестный снимок отвергается
      до создания бакета.
- [ ] WHEN подтверждены снимок и новое имя THEN одна операция создаёт пустую цель и сверяет
      результат с манифестом; видны запуск, итог и незавершённое восстановление, исходные
      объекты и links не меняются.
- [ ] WHEN цель занята, манифест повреждён, запрос повторён или потерян ответ THEN нет записи
      поверх существующих данных или второго бакета; компенсация не удаляет непустую, чужую
      или связанную цель.
- [ ] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/backups.md` отражают права, ограничения и способ проверки.

## Checks

- На изолированном S3 проверить полный и прерванный снимки, несовпадение контрольной суммы,
  параллельные запросы и сравнить содержимое внутри теста без выдачи его агенту.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- `make test`, `taskmoor validate`.

## Limits / non-goals

Не импортировать в существующий бакет, не выдавать ключи/содержимое и не перепривязывать
приложения. Не расширять восстановление на БД и тома.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `POST E/buckets/{bucketID}/backups/{bbID}/restore` (панель).

`internal/server/bucket_backup_handlers.go:217–290` — выбор и создание цели;
`internal/bucketbackup/service.go:387–494` — запуск и проверка;
`internal/server/bucket_handlers.go:281–299` — список снимков.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
