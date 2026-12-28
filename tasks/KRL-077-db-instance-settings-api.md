---
id: KRL-077
title: Менять версию и внешние порты сервера БД с подтверждением
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-077-db-instance-settings-api.md
  - internal/api/db_settings*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_db_settings*.go
  - internal/server/db_instance_handlers.go
  - internal/server/port_handlers.go
  - internal/dbservice/instance.go
  - internal/dbservice/proxy.go
  - internal/database/queries/db_instances.sql
  - internal/database/gen/db_instances.sql.go
  - internal/database/gen/querier.go
  - internal/mcpsrv/tools.go
  - internal/mcpsrv/db_settings*.go
  - internal/mcpsrv/server_test.go
  - internal/krillcli/cli/root.go
  - internal/krillcli/cli/db_settings*.go
  - internal/krillcli/client/db_settings*.go
  - internal/krillcli/client/client_drift_test.go
  - internal/server/krillcli_client_test.go
  - docs/internals/databases.md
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

Разделить обновление образа и публикацию портов на явные операции с прогнозом перезапуска и
проверкой результата.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN подтверждена разрешённая версия своего движка THEN перед записью сверяются текущая
      версия и занятость, обновление проходит через UpdateAndDeployInstance, клиент видит
      отказ, ожидание или фактический результат.
- [ ] WHEN открывают или закрывают data-порт либо console-порт S3 THEN пропуск не очищает
      второй порт, проверяются диапазон 1–65535, пара портов, app_ports и другие БД; внешняя
      доступность не подразумевается.
- [ ] WHEN два клиента заняли один порт, начат перенос или повторена старая команда THEN нет
      двойной публикации и лишнего перезапуска; видны конфликт или расхождение сохранённого и
      применённого.
- [ ] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/SKILL.md` отражают права, ограничения и способ проверки.

## Checks

- На изолированной сети проверить коллизию с приложением и соседней БД, закрытие порта,
  неподдерживаемый образ и прерванный deploy; сверить прокси и сервис.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Без произвольного образа с доступом к данным, автомиграции major, правки firewall и
S3-домена (KRL-036). Не открывать порты по умолчанию.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

`internal/server/db_instance_handlers.go:176–211` — проверки портов;
`internal/server/db_instance_handlers.go:462–558` — version и пара портов;
`internal/dbservice/instance.go:108` — обновление с запуском.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
