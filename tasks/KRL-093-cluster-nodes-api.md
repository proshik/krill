---
id: KRL-093
title: Управлять рабочими узлами через ограниченный операторский контракт
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-093-cluster-nodes-api.md
  - internal/api/nodes*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_nodes*.go
  - internal/server/node_handlers.go
  - internal/cluster/join.go
  - internal/database/queries/node_labels.sql
  - internal/database/gen/node_labels.sql.go
  - internal/database/gen/querier.go
  - internal/database/queries/cluster_nodes.sql
  - internal/database/gen/cluster_nodes.sql.go
  - internal/mcpsrv/tools.go
  - internal/mcpsrv/nodes*.go
  - internal/mcpsrv/server_test.go
  - internal/krillcli/cli/root.go
  - internal/krillcli/cli/nodes*.go
  - internal/krillcli/client/nodes*.go
  - internal/krillcli/client/client_drift_test.go
  - internal/server/krillcli_client_test.go
  - docs/internals/cluster.md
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

Получить инвентарь, состояние задач, диагностические проверки сети и MTU; ограничить
изменение кластера заранее одобренными рабочими узлами.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN оператор выбирает узел THEN видны стабильный Swarm ID, роль, состояние, размещение,
      метка и результат проверки; устаревший снимок не разрешает изменение по имени.
- [ ] WHEN подтверждены метка или active/drain THEN повтор идемпотентен, недопустимая метка,
      неизвестная роль и попытка drain управляющего узла отвергаются; список затронутых
      сервисов известен заранее.
- [ ] WHEN запрошены join или remove THEN до отдельного решения владельца они закрыты. Для
      допуска нужны проверенный хост с доверенным ключом вне модели, точный план и
      подтверждение; при закреплённых ресурсах, неуверенности в ID или повторном запросе —
      никакого force и второго join.
- [ ] WHEN токен не `operator` или его владелец потерял роль admin/owner организации либо
      instance admin THEN отказ до обращения к инфраструктуре, в том числе в открытой
      MCP-сессии; `write` и `provision` недостаточны.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/SKILL.md` отражают права, ограничения и способ проверки.

## Checks

- На одноразовом Swarm проверить выбор и drain worker, смену роли, недоступную ноду, отказ SSH
  при другом host key и запрет удаления занятого узла. Не трогать рабочий кластер.
- На локальном изолированном сервере с тестовой PostgreSQL сравнить REST, MCP и собранный
  krill-cli, включая потерю каждой роли, отключённый API и активный ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Без произвольных SSH-команд, экспорта ключей/токена Swarm, удаления manager и правки
firewall. Размещение приложения — KRL-070, проверка на реальном новом узле — KRL-013.
Не использовать права администратора организации вместо `operator`. Не расширять список
разрешений активного ingress. Не возвращать и не журналировать секреты.

## Context

`internal/server/node_handlers.go:46–77` — снимок;
`internal/server/node_handlers.go:280–350` — метка и SSH;
`internal/server/node_handlers.go:450–525` — MTU, availability и защита удаления.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
