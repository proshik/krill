---
id: KRL-072
title: Настраивать аргументы сборки и ссылки на секреты BuildKit
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-072-app-build-inputs-api.md
  - internal/api/build_inputs*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_build_inputs*.go
  - internal/server/api_handlers.go
  - internal/server/api_handlers_test.go
  - internal/server/app_handlers.go
  - internal/api/config.go
  - internal/database/queries/applications.sql
  - internal/database/gen/applications.sql.go
  - internal/database/gen/querier.go
  - internal/mcpsrv/tools.go
  - internal/mcpsrv/build_inputs*.go
  - internal/mcpsrv/server_test.go
  - internal/krillcli/cli/root.go
  - internal/krillcli/cli/build_inputs*.go
  - internal/krillcli/client/build_inputs*.go
  - internal/krillcli/client/client_drift_test.go
  - internal/server/krillcli_client_test.go
  - docs/internals/deploy.md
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

Сохранять входы сборки Dockerfile, не раскрывая существующие значения и не превращая build
args в канал передачи секретов.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN переданы несекретные аргументы и разрешённая ссылка на секрет, введённый владельцем
      вне модели THEN следующая сборка получает нужные входы; чтение возвращает только имена и
      наличие, сохранение не запускает сборку.
- [ ] WHEN секрет пропущен, включая недоступный для расшифровки THEN он не затирается; явная
      замена или очистка требует отдельного согласия и ревизии.
- [ ] WHEN ключ повторяется, ссылка чужая, источник не Dockerfile либо ревизия сменилась THEN
      ни одна часть набора не записана; повтор того же изменения не дублирует ключи.
- [ ] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/SKILL.md` отражают права, ограничения и способ проверки.

## Checks

- Собрать тестовый Dockerfile локально через BuildKit с контрольным секретом без его печати,
  проверить отсутствие значения в ответах, argv, логе сборки и ошибках; проверить случай смены
  ключа шифрования.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Не добавлять хранилище секретов без решения владельца. До согласования защищённого ввода —
только аргументы и сохранение уже заданных секретов; не принимать секрет в аргументах MCP.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

`internal/server/app_handlers.go:232–262` — отсутствие поля сохраняет секрет;
`internal/api/config.go:38–49` — имена; `internal/database/queries/applications.sql:49` —
парная запись.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
