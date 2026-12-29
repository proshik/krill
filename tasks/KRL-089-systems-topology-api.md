---
id: KRL-089
title: Управлять системами окружения и видеть топологию организации
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
touches:
  - tasks/KRL-089-systems-topology-api.md
  - internal/api/systems*.go
  - internal/server/api_routes_workspace.go
  - internal/server/api_systems*.go
  - internal/server/system_handlers.go
  - internal/server/topology_handlers.go
  - internal/topology/env.go
  - internal/topology/graph.go
  - internal/database/queries/systems.sql
  - internal/database/gen/systems.sql.go
  - docs/guides/systems.md
  - internal/mcpsrv/tools_workspace.go
  - internal/mcpsrv/systems*.go
  - internal/krillcli/cli/commands_workspace.go
  - internal/krillcli/cli/systems*.go
  - internal/krillcli/client/systems*.go
  - internal/server/krillcli_systems*_test.go
  - docs/internals/cluster.md
  - docs/internals/agent-api/workspace.md
  - docs/guides/agent-api/workspace.md
  - skills/krill-deploy/references/workspace.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Читать связи и размещение без графического интерфейса и изменять только группировку
приложений.

Решение по правам согласовано 2026-12-29. Схема окружения и список/содержимое систем
включая пустые — `read` и действующая роль `member`, `admin` или `owner` организации.
Топология организации с фильтром проекта или без него — `read` и действующая роль
`admin`/`owner` организации, без требования роли администратора экземпляра.
Создание, переименование, добавление, снятие, перенос приложения и удаление группы —
только существующий `operator` при одновременно действующих ролях `admin`/`owner`
организации и администратора экземпляра. Каждая запись требует ожидаемую ревизию,
перенос — явный источник и назначение, удаление — явное подтверждение.

Решение применяется к старым и новым токенам без перевыпуска: новые чтения доступны
по указанным ролям; старые действующие `operator` получают управление группами;
`write` и `provision` не получают новых прав записи. Схема и выдача токенов, права
панели и allowlist fixed/return-only не меняются.

## Acceptance

- [x] WHEN запрошена схема окружения или топология с фильтром проекта THEN видны свои
      приложения, бакеты, базы, серверы и связи, фактическое размещение отделено от желаемого,
      найденные по DSN связи помечены без вывода DSN; топология требует org admin.
- [x] WHEN система создана, переименована, в неё добавлено либо из неё снято приложение THEN
      учтены пустые группы и предел одной системы на приложение, повтор сохраняет состав,
      перенос из другой требует явного намерения.
- [x] WHEN поступило подтверждённое удаление группы, устаревшая ревизия или ссылка из
      соседнего окружения THEN в первом случае исчезает только группа и членство, в остальных
      нет изменений.
- [x] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [x] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/workspace.md` отражают права, ограничения и способ проверки.

## Checks

- На двух тестовых окружениях проверить конкурирующее назначение, скрытый DSN, пустую группу и
  недоступный Swarm; сравнить граф с UI без вывода адресов и секретов.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Без модификации размещения, запуска сервисов и глобальной карты чужих организаций. Не
дублировать визуализацию Link из KRL-006.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `GET O/topology` (панель).

`internal/server/system_handlers.go:19–26` и `internal/server/system_handlers.go:174–272` —
сборка и членство; `internal/server/topology_handlers.go:42–64` и
`internal/server/topology_handlers.go:259` — граф; `internal/server/server.go:529–531` —
роль.
Проверены локальные REST, MCP и собранный CLI с временной PostgreSQL, включая активный
ingress, fixed/return-only и выключенный API, обновление живых ролей, конкурентную
панель, каскады и недоступный источник размещения. Реальный Swarm не использовался.
Фактическое размещение наблюдается по сервисам, а не атомарно на весь Swarm; при
недоступном или неполном наблюдении возвращается `actual.known: false`.

При повторной проверке собранного CLI подтверждены десятичный фильтр проекта,
отказ до HTTP при дубле, безопасный отказ при повреждённой квитанции или ошибке
прокси и точные большие ID. Add/remove/move через CLI и MCP проверены по фактическому
членству в PostgreSQL; ресурсы, связи и наблюдаемое размещение сопоставлены
с графом и схемой панели на тестовой фикстуре.
