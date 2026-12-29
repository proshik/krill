---
id: KRL-084
title: Проверять объекты и готовить безопасное восстановление PostgreSQL и томов
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-084-backup-recovery-api.md
  - internal/api/recovery*.go
  - internal/api/data_services.go
  - internal/server/api_routes_data.go
  - internal/server/api_routes_backups.go
  - internal/server/api_recovery*.go
  - internal/api/backups.go
  - internal/server/api_diagnostics.go
  - internal/krillcli/cli/diag.go
  - internal/server/backup_handlers.go
  - internal/server/volume_backup_handlers.go
  - internal/backup/service.go
  - internal/volume/service.go
  - docs/internals/deploy.md
  - docs/guides/backups.md
  - internal/mcpsrv/tools_backups.go
  - internal/mcpsrv/recovery*.go
  - internal/krillcli/cli/commands_backups.go
  - internal/krillcli/cli/recovery*.go
  - internal/krillcli/client/recovery*.go
  - internal/server/krillcli_recovery*_test.go
  - docs/internals/databases.md
  - docs/internals/agent-api/backups.md
  - docs/guides/agent-api/backups.md
  - skills/krill-deploy/references/backups.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Дать администратору каталог доступных копий и проверяемый план восстановления точного
объекта в точную цель. Отдельно согласовать с владельцем допустимость исполнения для каждого
вида.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN выбрана конфигурация THEN доступны только её объекты с безопасными ID, временем и
      размером; произвольный ключ S3, другой префикс или подмена объекта не принимаются.
- [ ] WHEN запрошен план THEN видны вид копии, цель, риск замены, необходимость остановки и
      резервной копии, занятость и несовместимость узла; план не пишет в БД приложения и не
      останавливает сервис.
- [ ] WHEN нет согласованного протокола исполнения, точного подтверждения, актуальной копии
      либо гарантий эксклюзивности THEN исполнение закрыто. Зафиксировано решение по обоим
      видам в матрице; исключение требует явной причины владельца.
- [ ] WHEN исполнение разрешено владельцем THEN привязать подтверждение к цели, версии объекта
      и одноразовой операции; повтор не перезаписывает данные. Для PostgreSQL требовать
      доверенный дамп и транзакцию, для тома — верный узел, отсутствие писателей, явный исход
      возврата реплик и план выхода при частичной распаковке.
- [ ] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/backups.md` отражают права, ограничения и способ проверки.

## Checks

- На одноразовых БД, томе и S3 проверить чужой ключ, подмену после плана, конфликт с
  deploy/backup и отсутствие побочных эффектов отказа. Разрешённую запись проверить только на
  синтетических данных с обрывом потока и сверкой результата.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- `make test`, `taskmoor validate`.

## Limits / non-goals

Без скачивания содержимого, произвольного SQL, автоостановки при просмотре и обещания
атомарности распаковки. Без согласия не открывать apply и не отмечать его выполненным.
Бакеты — KRL-085.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `GET E/databases/{dbID}/backups/{backupID}/objects` (панель).

`internal/server/backup_handlers.go:192–238` и
`internal/server/volume_backup_handlers.go:172–216` — UI;
`internal/backup/service.go:344–360` — psql; `internal/volume/service.go:296–354` —
остановка и замена содержимого.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
