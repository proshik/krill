---
id: KRL-094
title: Проверять и подтверждать политику firewall без обхода автоотката
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-094-firewall-controls-api.md
  - internal/api/firewall*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_routes_operations.go
  - internal/server/api_firewall*.go
  - internal/server/firewall_handlers.go
  - internal/server/panel_handlers.go
  - internal/firewall/apply.go
  - internal/firewall/probe.go
  - docs/internals/security.md
  - internal/mcpsrv/tools_operations.go
  - internal/mcpsrv/firewall*.go
  - internal/krillcli/cli/commands_operations.go
  - internal/krillcli/cli/firewall*.go
  - internal/krillcli/client/firewall*.go
  - internal/server/krillcli_firewall*_test.go
  - docs/internals/networking.md
  - docs/internals/agent-api/operations.md
  - docs/guides/agent-api/operations.md
  - skills/krill-deploy/references/operations.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Перенести в операторский контракт состояние правил и расхождений, lockdown, независимое
подтверждение и явное открытие кластера.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN оператор читает план THEN видны расхождения по узлам, ожидаемая область изменения,
      неопределённые проверки и срок отката, а не SSH-данные или произвольный ruleset.
- [ ] WHEN согласованное применение запущено THEN для workers проверяется Swarm Ready, для
      control plane остаётся один снимок; повтор и конкурирующее закрытие порта панели не
      заменяют активный снимок, показан частичный результат.
- [ ] WHEN подтверждение пришло по старому соединению, от self-probe, после таймаута или для
      другого применения THEN оно не отменяет откат. До доказанного свежего доступа и явного
      согласия не подтверждать; открытие требует самостоятельного решения.
- [ ] WHEN токен не `operator` или его владелец потерял роль admin/owner организации либо
      instance admin THEN отказ до обращения к инфраструктуре, в том числе в открытой
      MCP-сессии; `write` и `provision` недостаточны.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/operations.md` отражают права, ограничения и способ проверки.

## Checks

- В одноразовой изолированной среде systemd/nftables проверить новое и старое соединения,
  отсутствие Confirm, повтор и общую блокировку с панелью. Сверить протокол с KRL-010 без
  реального сервера.
- На локальном изолированном сервере с тестовой PostgreSQL сравнить REST, MCP и собранный
  krill-cli, включая потерю каждой роли, отключённый API и активный ingress.
- `make test`, `taskmoor validate`.

## Limits / non-goals

Если транспорт не доказывает новый путь, не открывать Apply/Confirm на нём; зафиксировать
исключение с владельцем. Не давать произвольные правила, shell или автоматическое
подтверждение MCP-сессией.
Не использовать права администратора организации вместо `operator`. Не расширять список
разрешений активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `GET O/firewall` (панель).

`internal/server/firewall_handlers.go:261–295` — обзор и порядок;
`internal/server/firewall_handlers.go:437–495` и
`internal/server/firewall_handlers.go:516–569` — общая блокировка и подтверждение;
`internal/server/firewall_handlers.go:649` — открытие.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
