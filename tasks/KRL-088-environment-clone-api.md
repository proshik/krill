---
id: KRL-088
title: Проверять классификацию переменных и клонировать окружение
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-088-environment-clone-api.md
  - internal/api/env_clone*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_env_clone*.go
  - internal/server/environment_clone_handlers.go
  - internal/server/app_handlers.go
  - internal/envclone/service.go
  - internal/envtext/envtext.go
  - internal/api/config.go
  - docs/internals/databases.md
  - docs/guides/environments.md
  - internal/mcpsrv/tools.go
  - internal/mcpsrv/env_clone*.go
  - internal/mcpsrv/server_test.go
  - internal/krillcli/cli/root.go
  - internal/krillcli/cli/env_clone*.go
  - internal/krillcli/client/env_clone*.go
  - internal/krillcli/client/client_drift_test.go
  - internal/server/krillcli_client_test.go
  - docs/internals/security.md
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

Повторить безопасный сценарий панели в пределах одного проекта, с предварительной проверкой
того, что перейдёт в клон.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN администратор проверяет или меняет классификацию env THEN видны имена и признак, не
      значения; перевод в public требует явного подтверждения конкретных ключей и ревизии. Без
      него секрет остаётся секретом.
- [ ] WHEN запрошен клон по ключу запроса THEN публикация атомарна: секреты пусты,
      общедоступные литералы следуют правилам копирования, DB links переназначены на пустые
      ресурсы, нет внешних портов, бакетов, систем, webhook, данных или деплоя.
- [ ] WHEN повторён ключ, цель занята, права изменились, ACL небезопасны или операция прервана
      THEN идентичный запрос находит прежний итог, иные параметры конфликтуют, частичный клон
      невидим; видно ожидание очистки без повторного запуска provisioning.
- [ ] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/SKILL.md` отражают права, ограничения и способ проверки.

## Checks

- На временном Postgres проверить запрет PUBLIC CONNECT, обрыв после создания роли и
  восстановление журнала, две классификации и неизменность источника. Проверить запрет чтения
  значений клона.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- `make test`, `taskmoor validate`.

## Limits / non-goals

Без копирования production-данных, обхода изоляции или снятия прав PUBLIC от имени агента.
KRL-060 меняет набор значений, не принимает решение о рассекречивании.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

`internal/server/environment_clone_handlers.go:14–31` — форма;
`internal/envclone/service.go:97–122` и `internal/envclone/service.go:446` — резерв и
recovery; `internal/server/app_handlers.go:996–1001` и `internal/envtext/envtext.go:97–115`
— public keys; `docs/guides/environments.md:11–26` — правила.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
