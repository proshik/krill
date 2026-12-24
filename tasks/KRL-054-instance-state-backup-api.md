---
id: KRL-054
title: Запускать и проверять резервную копию состояния Krill через API
kind: feature
status: backlog
priority: 2
component: krill
depends_on: []
touches:
  - tasks/KRL-054-instance-state-backup-api.md
  - internal/statebackup/**
  - internal/database/migrations/000070_state_backup_operations.*.sql
  - internal/database/queries/state_backup.sql
  - internal/database/gen/state_backup.sql.go
  - internal/database/gen/models.go
  - internal/database/gen/querier.go
  - internal/api/*backup*.go
  - internal/server/server.go
  - internal/server/*statebackup*.go
  - internal/mcpsrv/**
  - internal/krillcli/**
  - docs/internals/agent-api.md
  - docs/internals/operations.md
harness: any
reviews: {spec: 0, code: 1}
created: "2026-12-24"
---

## Goal

До обновления Krill запустить штатный снимок его БД и подтвердить результат
конкретного запуска без похода в панель или SSH.

## Acceptance

- [x] REST, MCP и krill-cli предоставляют состояние и запуск по сохранённой
      конфигурации, только для оператора с живым правом администратора инстанса.
      Запуск возвращает ID, по которому можно дождаться отдельного результата.
- [x] Статус различает текущую операцию, подтверждённую выгрузку, отказ и
      неопределённый результат. Старый успешный снимок не принимается за результат
      нового; одинаковый повтор не создаёт второй снимок. Ручной и плановый запуск
      используют те же ограничения параллельности, что и панель.
- [x] Ответ не раскрывает DSN, S3-ключи, ключи шифрования, ссылки с учётными
      данными или необработанные ошибки внешних систем.

## Checks

- На изолированном стенде проверить выгрузку в тестовое объектное хранилище,
  занятый бэкап, недоступное хранилище, повтор запроса и доступ без прав.
- `make test`.

## Limits / non-goals

Без восстановления, скачивания содержимого и редактирования хранилища по API.
Не менять форматы существующих бэкапов ресурсов и не подменять проверку восстановления.

## Context

В сессиях обновления перед переключением запускали снимок и проверяли его
выгрузку по SSH. Штатная кнопка вызывает `runStateBackup`
(`internal/server/statebackup_handlers.go:182`); `/api/v1/backups` обслуживает
бэкапы ресурсов (`internal/api/backups.go:233`). Новый API пока не проверен.
