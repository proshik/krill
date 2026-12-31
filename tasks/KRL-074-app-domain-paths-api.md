---
id: KRL-074
title: Править пути существующего домена и снимать вторичное назначение
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-074-app-domain-paths-api.md
  - internal/api/domain_paths*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_routes_apps.go
  - internal/server/api_domain_paths*.go
  - internal/krillcli/cli/domain_settings.go
  - internal/krillcli/client/domain_settings.go
  - internal/mcpsrv/domain_settings.go
  - internal/server/api_handlers.go
  - internal/server/api_handlers_test.go
  - internal/server/domain_handlers.go
  - internal/server/domain_handlers_test.go
  - internal/server/domain_share_test.go
  - internal/server/domain_redirect_test.go
  - internal/server/domain_protection_test.go
  - internal/server/app_handlers.go
  - internal/web/templates/app_detail.templ
  - internal/web/templates/app_detail_templ.go
  - internal/web/templates/app_domains.templ
  - internal/web/templates/app_domains_templ.go
  - internal/hostshare/settings_test.go
  - internal/hostshare/store_test.go
  - internal/hostshare/domain_paths*.go
  - cmd/krill/domain_settings_test.go
  - docs/internals/ui.md
  - test/acceptance/statebackup_domain_test.go
  - scripts/environment-clone-live.browser.js
  - scripts/environment-clone.browser.js
  - internal/server/api_domain_settings.go
  - internal/api/domain_settings.go
  - internal/hostshare/settings.go
  - internal/hostshare/store.go
  - internal/database/queries/domains.sql
  - internal/database/gen/domains.sql.go
  - docs/guides/domains.md
  - internal/mcpsrv/tools_domains.go
  - internal/mcpsrv/domain_paths*.go
  - internal/krillcli/cli/commands_domains.go
  - internal/krillcli/cli/domain_paths*.go
  - internal/krillcli/client/domain_paths*.go
  - internal/server/krillcli_domain_paths*_test.go
  - docs/internals/networking.md
  - docs/internals/agent-api/domains.md
  - docs/guides/agent-api/domains.md
  - skills/krill-deploy/references/domains.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Дополнить KRL-059 операциями над маршрутами, не заменяя уже доступные переключатели и
создание домена.

Согласовано: stock-чтение с `read` и живым членством; замена путей и снятие только с
`operator` и живыми правами администратора организации и инстанса, включая ранее выданные
токены. Панель использует отдельные cookie-права. Нужны точные host, ID и ревизия;
`all_paths` и снятие требуют явного подтверждения хоста. После снятия без замены — 404.
Результат записи не подтверждает живой маршрут: проверить фактический backend до передачи пути.

## Acceptance

- [x] WHEN задан полный набор путей с ревизией THEN общая проверка hostshare сохраняет
      непересекающиеся сегменты, не сбрасывает TLS и защиту, отдельно сообщает об обновлении
      labels и непроверенном маршруте.
- [x] WHEN освобождается домен THEN требуются явное подтверждение конкретного назначения и
      свежая ревизия; основной, последний, зарезервированный или чужой домен удалить нельзя.
- [x] WHEN два приложения спорят за путь или catch-all, меняется primary либо запрос повторён
      со старой ревизией THEN не более одной совместимой записи под блокировкой хоста,
      конфликт без автоповтора и изменений соседей.
- [x] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [x] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/domains.md` отражают права, ограничения и способ проверки.

## Checks

- На локальном Traefik проверить /api, /api/v1, /apix, redirect, конфликт между окружениями и
  отказ sync после записи. Сопоставить с KRL-019 и KRL-020 без их live-прогона.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Без смены DNS, обхода резервов панели/Link и удаления приложений. Не трактовать пустые пути
как безопасное отключение.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `POST A/domains/{domainID}/exposure` (панель).

`internal/server/domain_handlers.go:209–266` — exposure с путями и удаление;
`internal/hostshare/settings.go:82–164` — условная правка;
`internal/api/domain_settings.go:97–106` — блокировка ingress.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
