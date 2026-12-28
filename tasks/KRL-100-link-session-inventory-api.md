---
id: KRL-100
title: Показывать сеансы Link и разрешённые сервисы без адресов и ключей
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
touches:
  - tasks/KRL-100-link-session-inventory-api.md
  - internal/api/link_inventory*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_link_inventory*.go
  - internal/server/link_handlers.go
  - internal/server/link_egress_handlers.go
  - internal/api/link.go
  - internal/link/service_egress.go
  - docs/guides/link.md
  - internal/mcpsrv/tools.go
  - internal/mcpsrv/link_inventory*.go
  - internal/mcpsrv/server_test.go
  - internal/krillcli/cli/root.go
  - internal/krillcli/cli/link_inventory*.go
  - internal/krillcli/client/link_inventory*.go
  - internal/krillcli/client/client_drift_test.go
  - internal/server/krillcli_client_test.go
  - docs/internals/networking.md
  - docs/internals/agent-api.md
  - docs/internals/agent-api-coverage.md
  - docs/guides/agent-api.md
  - docs/guides/krill-cli.md
  - skills/krill-deploy/SKILL.md
harness: any
reviews: {spec: 0, code: 1}
created: "2026-12-28"
---

## Goal

Дополнить операторскую диагностику данными панели, которых нет в LinkStatus и счётчиках
трафика.

## Acceptance

- [ ] WHEN оператор запрашивает состояние клиента или peer THEN видны доступные версия другой
      стороны, время подключения, задержка, состояние требований и привязка к конкретному
      сеансу; разрыв отличим от нулевой задержки.
- [ ] WHEN запрошены сервисы и разрешённые направления THEN для роли показаны предлагаемые и
      разрешённые назначения, привязка к peer и возможность выбора разрешённых организационных
      ID без превращения токена в каталог чужих ресурсов.
- [ ] WHEN сеанс сменился либо данные неполны THEN не склеивать чужие счётчики и не делать
      вывод о доставке, повтор чтения ничего не меняет.
- [ ] WHEN токен не `operator` или его владелец потерял роль admin/owner организации либо
      instance admin THEN отказ до обращения к инфраструктуре, в том числе в открытой
      MCP-сессии; `write` и `provision` недостаточны.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/SKILL.md` отражают права, ограничения и способ проверки.

## Checks

- На изолированной паре Link проверить подключение, переподключение, отключённый peer, снятый
  grant и отказ provision. Сравнить представление с панелью без реальных имён.
- На локальном изолированном сервере с тестовой PostgreSQL сравнить REST, MCP и собранный
  krill-cli, включая потерю каждой роли, отключённый API и активный ingress.
- `make test`, `taskmoor validate`.

## Limits / non-goals

Только безопасные метаданные, без адресов подключения, содержимого запросов и ключей.
KRL-055 уже даёт traffic, KRL-102 добавляет CLI к старому API, KRL-006 относится к
визуализации.
Не использовать права администратора организации вместо `operator`. Не расширять список
разрешений активного ingress. Не возвращать и не журналировать секреты.

## Context

`internal/server/link_handlers.go:90–170` — состояние сеанса;
`internal/server/link_egress_handlers.go:98–153` — сервисы; `internal/api/link.go:35–71` —
текущий ответ; `internal/link/service_egress.go:223–249` — выборка.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
