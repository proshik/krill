---
id: KRL-075
title: Управлять basic auth и IP-фильтром маршрута
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-075-app-domain-protection-api.md
  - internal/api/domain_protection*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_routes_apps.go
  - internal/server/api_domain_protection*.go
  - internal/krillcli/cli/domain_settings.go
  - internal/krillcli/client/domain_settings.go
  - internal/mcpsrv/domain_settings.go
  - internal/server/api_handlers.go
  - internal/server/api_handlers_test.go
  - internal/server/domain_handlers.go
  - internal/server/api_domain_settings.go
  - internal/api/domain_settings.go
  - internal/hostshare/settings.go
  - internal/database/queries/domains.sql
  - internal/database/gen/domains.sql.go
  - docs/guides/domains.md
  - internal/mcpsrv/tools_domains.go
  - internal/mcpsrv/domain_protection*.go
  - internal/krillcli/cli/commands_domains.go
  - internal/krillcli/cli/domain_protection*.go
  - internal/krillcli/client/domain_protection*.go
  - internal/server/krillcli_domain_protection*_test.go
  - docs/internals/networking.md
  - docs/internals/agent-api/domains.md
  - docs/guides/agent-api/domains.md
  - skills/krill-deploy/references/domains.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Изменять защиту выбранного домена без чтения паролей, хешей или выгрузки списка сетей
агенту.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN добавлен пользователь через защищённый ввод владельца или задан валидный список
      CIDR THEN видны безопасные идентификаторы, количество правил, ревизия и результат
      синхронизации; HTTP-проверка отличает разрешённый запрос от запрещённого.
- [ ] WHEN удаляется пользователь или ослабляется фильтр THEN нужны точная цель, согласие и
      актуальная ревизия; отсутствие поля не очищает список и не отключает другую защиту.
- [ ] WHEN CIDR неверен, пользователь повторяется либо одновременно меняются маршруты THEN нет
      частичной записи, повтор не снимает защиту, конфликт или сбой sync не выдаётся за
      действующую политику.
- [ ] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/domains.md` отражают права, ограничения и способ проверки.

## Checks

- Проверить на локальном Traefik два приложения на одном хосте, отказ без авторизации, запрет
  по IP, повтор и ошибку синхронизации. Искать маркер пароля и хеша в логах и выводе.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Без передачи пароля через модель; если защищённый ввод не согласован, не открывать запись
пароля. Не менять IP-фильтр панели или резервы relay.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `POST A/domains/{domainID}/basic-auth` (панель).

`internal/server/domain_handlers.go:434–518` — пользователи и сети;
`internal/api/config.go:93–100` — виды защиты;
`internal/server/api_domain_settings.go:18–60` — синхронизация.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
