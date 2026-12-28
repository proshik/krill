---
id: KRL-078
title: Переносить экземпляр БД с томом без удаления источника
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-078-db-node-move-api.md
  - internal/api/db_move*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_db_move*.go
  - internal/server/db_instance_handlers.go
  - internal/dbservice/migrate.go
  - internal/dbservice/instance.go
  - docs/internals/cluster.md
  - internal/mcpsrv/tools.go
  - internal/mcpsrv/db_move*.go
  - internal/mcpsrv/server_test.go
  - internal/krillcli/cli/root.go
  - internal/krillcli/cli/db_move*.go
  - internal/krillcli/client/db_move*.go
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

Предоставить предварительную проверку и подтверждаемый перенос одного экземпляра на
выбранный узел с наблюдаемым исходом.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN запрошен план переноса THEN показаны целевой узел, расхождение записи с живой
      задачей, простой и условия допуска; план ничего не останавливает.
- [ ] WHEN владелец подтвердил точные источник, цель и ревизию THEN штатный перенос сохраняет
      исходный том, выдаёт идентификатор и различает принятый запрос, завершение, возврат и
      неизвестный исход.
- [ ] WHEN утерян ответ, идёт deploy, изменился узел либо копирование оборвалось THEN нет
      второго переноса или параллельного писателя, виден безопасный путь сверки без
      автоматической очистки.
- [ ] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/SKILL.md` отражают права, ограничения и способ проверки.

## Checks

- В изолированном двухузловом тесте проверить контрольную строку, дубликат во время
  копирования, отказ недоступного узла и сохранность источника. Не заменять реальную проверку
  KRL-012.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- `make test`, `taskmoor validate`.

## Limits / non-goals

Не принимать delete_source, SSH, произвольный путь или команду. Нельзя подменять перенос
обновлением метаданных. Если нельзя доказать безопасность повторного запуска, блокировать
его.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

`internal/server/db_instance_handlers.go:577–642` — сверка положения и delete_source;
`internal/dbservice/migrate.go:40` и `internal/dbservice/migrate.go:118–291` — запуск,
перенос и возврат.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
