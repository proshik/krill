---
id: KRL-081
title: Разделить ротацию ключа бакета и отзыв предыдущего ключа
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-081-bucket-key-rotation-api.md
  - internal/api/bucket_keys*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_bucket_keys*.go
  - internal/server/bucket_handlers.go
  - internal/dbservice/s3.go
  - internal/database/queries/s3_buckets.sql
  - internal/database/gen/s3_buckets.sql.go
  - internal/database/gen/querier.go
  - docs/guides/buckets.md
  - internal/mcpsrv/tools.go
  - internal/mcpsrv/bucket_keys*.go
  - internal/mcpsrv/server_test.go
  - internal/krillcli/cli/root.go
  - internal/krillcli/cli/bucket_keys*.go
  - internal/krillcli/client/bucket_keys*.go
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

Провести смену ключа без передачи его агенту и не лишить работающие приложения доступа до
переключения.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN подтверждена ротация для точной версии управляемого ключа THEN создаётся одна новая
      пара, предыдущая остаётся действующей, видны потребители и необходимость применить
      настройки, но не материал ключей.
- [ ] WHEN предыдущий ключ ещё хранится или ответ потерян THEN повтор не создаёт третью пару;
      доступно состояние для сверки без новой ротации.
- [ ] WHEN подтверждён отзыв именно предыдущего поколения THEN текущий ключ не затронут,
      устаревшее подтверждение и чужой бакет не дают отозвать другой ключ; неуправляемый ключ
      не удаляется.
- [ ] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/SKILL.md` отражают права, ограничения и способ проверки.

## Checks

- На временном S3 проверить доступ тестового потребителя до смены, после отдельного deploy и
  после отзыва, конкурентные запросы, ошибку mc и отсутствие ключей в выводе.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Без автоматического отзыва, раскрытия ключей или перевыпуска root. Не считать сохранённую
связь доказательством обновления потребителя.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

`internal/server/bucket_handlers.go:313–393` — два шага;
`internal/database/queries/s3_buckets.sql:31–40` — смена и очистка;
`internal/dbservice/s3.go:208–220` — principal.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
