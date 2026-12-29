---
id: KRL-095
title: Управлять доменом панели и доступом к прямому порту с защитой от блокировки
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-095-panel-domain-api.md
  - internal/api/panel_domain*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_routes_operations.go
  - internal/server/api_panel_domain*.go
  - internal/server/panel_handlers.go
  - internal/server/firewall_handlers.go
  - internal/panel/panel.go
  - internal/panel/store.go
  - internal/database/queries/panel_gateway.sql
  - internal/database/gen/panel_gateway.sql.go
  - docs/internals/security.md
  - internal/mcpsrv/tools_operations.go
  - internal/mcpsrv/panel_domain*.go
  - internal/krillcli/cli/commands_operations.go
  - internal/krillcli/cli/panel_domain*.go
  - internal/krillcli/client/panel_domain*.go
  - internal/server/krillcli_panel_domain*_test.go
  - docs/internals/networking.md
  - docs/internals/agent-api/operations.md
  - docs/guides/agent-api/operations.md
  - skills/krill-deploy/references/operations.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Отделить настройку маршрута панели и его подтверждение от последующего закрытия прямого
порта и аварийного восстановления.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN проверен статус и выбран домен THEN учитываются резервы приложений и Link,
      состояние pending не равно active; подтверждение доступно только через ожидаемый
      защищённый домен с доверенным сертификатом.
- [ ] WHEN запрошены allowlist, HSTS или отключение домена THEN проверяются доступ самого
      вызывающего, активность домена, запасной путь, согласие и ревизия; смена Host или
      подложный forwarded-заголовок не служат доказательством.
- [ ] WHEN подтверждены закрытие, отдельный Confirm, открытие прямого порта или запись факта
      ручного открытия THEN действуют общий с firewall таймер и блокировка, подтверждение по
      новому соединению, проверка фактических правил и запрет повтора против другой операции.
- [ ] WHEN токен не `operator` или его владелец потерял роль admin/owner организации либо
      instance admin THEN отказ до обращения к инфраструктуре, в том числе в открытой
      MCP-сессии; `write` и `provision` недостаточны.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/operations.md` отражают права, ограничения и способ проверки.

## Checks

- На изолированных Traefik, тестовом TLS и nftables проверить неверный сертификат, попытку
  самоизоляции, истечение таймера, одновременный lockdown, рассинхронизацию правил и ручное
  открытие.
- На локальном изолированном сервере с тестовой PostgreSQL сравнить REST, MCP и собранный
  krill-cli, включая потерю каждой роли, отключённый API и активный ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Без обхода доказательства доступа и прямой записи флагов вместо firewall. До решения
владельца о способе подтверждения — только чтение и план, неподтверждаемые операции явно
исключить. KRL-094 не заменяет доменный Confirm.
Не использовать права администратора организации вместо `operator`. Не расширять список
разрешений активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `GET O/panel-domain`, `POST O/panel-domain` (панель).

`internal/server/panel_handlers.go:177` — HSTS; `internal/server/panel_handlers.go:435–576`
— домен и CIDR; `internal/server/panel_handlers.go:608–788` — direct port, включая record;
`internal/server/firewall_handlers.go:560` — общий переключатель.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
