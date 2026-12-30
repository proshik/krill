---
id: KRL-071
title: Создавать Dockerfile-приложение и менять источник сборки или образа
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-071-app-sources-api.md
  - internal/api/sources*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_routes_apps.go
  - internal/server/api_sources*.go
  - internal/server/api_handlers.go
  - internal/server/api_handlers_test.go
  - internal/server/app_handlers.go
  - internal/server/api_provision.go
  - internal/api/provision.go
  - internal/api/actions.go
  - internal/api/config.go
  - internal/deploy/deployer.go
  - internal/deploy/store.go
  - internal/hostshare/store.go
  - internal/database/queries/applications.sql
  - internal/database/gen/applications.sql.go
  - docs/guides/deployments.md
  - internal/mcpsrv/tools_apps.go
  - internal/mcpsrv/sources*.go
  - internal/krillcli/cli/commands_apps.go
  - internal/krillcli/cli/sources*.go
  - internal/krillcli/client/sources*.go
  - internal/server/krillcli_sources*_test.go
  - docs/internals/deploy.md
  - docs/internals/agent-api/apps.md
  - docs/guides/agent-api/apps.md
  - skills/krill-deploy/references/apps.md
  - internal/server/webhook_handlers.go
  - internal/server/webhook_handlers_test.go
  - internal/server/deploy_handlers_test.go
  - internal/deploy/app_lifecycle*.go
  - internal/deploy/source*.go
  - internal/builder/git*.go
  - internal/builder/builder*.go
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Дать отдельный от простого deploy контракт создания Git-приложения и выбора нового источника
для следующего развёртывания.

## Agreed contract

В рамках делегирования принят V1. Отдельный просмотр источника — `read` с живым членством;
создание Git и смена координат — только `operator` с живыми org admin/owner и instance admin.
Это относится и к уже выданным токенам; `write`/`provision` новых записей не получают, прежний
Deploy не меняет права. Для обеих записей нужно `confirm:true` после явного согласия оператора;
смена требует свежей ревизии, не меняет тип и не запускает Deploy. Точный повтор создания
возвращает существующий app; primary внутренний и эксклюзивный. Реальная смена блокируется
при активном auto-deploy, при Git credential/registry binding/build secrets на Git-приложении,
и при смене репозитория image с привязанным registry. Fixed/return-only не расширяются.
Старая форма панели сохраняет UX и допускает последнюю правку на момент POST, но не меняет
источник при отказе очереди и не подменяет принятую работу. Лексический выход из checkout
отклоняется до clone, фактический через symlinks — после clone и до Docker/build secrets.

## Acceptance

- [x] WHEN заданы окружение, имя, HTTPS-репозиторий, ветка, путь Dockerfile, порт и первичный
      домен THEN создано неразвёрнутое приложение с проверкой резерва хоста; точный повтор
      возвращает его, несовпадение — конфликт.
- [x] WHEN для существующего приложения явно выбрана новая Git-координата или пара image/tag
      THEN видны безопасный источник и требуемый обычный Deploy; отказ очереди не оставляет
      незапрошенную смену тега, уже принятая работа не подменяется.
- [x] WHEN URL содержит учётные данные, путь выходит из контекста, хост не совпадает с
      привязанным секретом или изменился источник между чтением и записью THEN отказ до
      клонирования, pull или передачи учётных данных.
- [x] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [x] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/apps.md` отражают права, ограничения и способ проверки.

## Checks

- Проверить на локальном Git, реестре и Swarm два разных коммита, занятый хост и отказ
  очереди. Сопоставить image Rebuild в UI с обычным Deploy; задокументировать эквивалент, не
  включать image в no-cache API.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Не менять тип существующего приложения, не возвращать URL с секретами. Теги и привязки —
KRL-092, аргументы — KRL-072; создание из образа уже есть.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `POST E/apps` (панель).

`internal/server/app_handlers.go:31–119` и `internal/server/app_handlers.go:828–860` —
формы; `internal/server/api_provision.go:255` — image; `internal/api/actions.go:38–117` —
tag и отказ image Rebuild; `internal/deploy/deployer.go:401–403` — re-pull.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
