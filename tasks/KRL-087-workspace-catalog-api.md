---
id: KRL-087
title: Находить ресурсы и управлять проектами и окружениями
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
touches:
  - tasks/KRL-087-workspace-catalog-api.md
  - internal/api/workspace*.go
  - internal/server/api_routes_workspace.go
  - internal/server/api_workspace*.go
  - internal/server/project_handlers.go
  - internal/server/search_handlers.go
  - internal/server/org_handlers.go
  - internal/server/env_pages.go
  - internal/org/service.go
  - internal/database/queries/projects.sql
  - internal/database/gen/projects.sql.go
  - internal/database/queries/environments.sql
  - internal/database/gen/environments.sql.go
  - docs/guides/environments.md
  - internal/mcpsrv/tools_workspace.go
  - internal/mcpsrv/workspace*.go
  - internal/krillcli/cli/commands_workspace.go
  - internal/krillcli/cli/commands_provision.go
  - internal/krillcli/cli/workspace*.go
  - internal/krillcli/client/workspace*.go
  - internal/server/krillcli_workspace*_test.go
  - docs/internals/cluster.md
  - docs/internals/agent-api/workspace.md
  - docs/guides/agent-api/workspace.md
  - skills/krill-deploy/references/workspace.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Дать точку входа из одного org-токена без знания ID приложений, в том числе для пустых
проектов и окружений.

## Access decision (2026-12-29)

Согласовано: обзор, каталог проектов и окружений, фильтр по проекту, статусы и
счётчики, поиск по именам доступны с `read` и живым `member`, `admin` или `owner`
в организации токена. Только безопасные метаданные; страница настроек и клона
остаётся за панелью. Создание проекта с описанием, создание окружения и
переименование проекта требуют `operator`, живого `admin` или `owner` организации
и администратора экземпляра одновременно.

Новые права действуют и для ранее выданных токенов без перевыпуска: все четыре
уровня получают чтения при членстве; только действующие `operator` с обеими
ролями получают три записи. `write` и `provision` не получают новых прав записи.
Только stock; права панели, выдача и схема токенов, fixed и return-only не меняются.

## Acceptance

- [x] WHEN запрошены обзор, фильтр по проекту или поиск THEN видны свои проекты, окружения,
      статусы и счётчики, поиск различает приложения, системы, базы, бакеты и серверы без
      секретов, глобальных узлов и ссылок панели.
- [x] WHEN создают проект с описанием и отдельно окружение THEN действуют правила slug
      панели, видны ID и актуальные пути, точный повтор не создаёт дубль. При переименовании
      проекта меняется отображаемое имя, но не slug.
- [x] WHEN путь неоднозначен, имя занято, родитель чужой или переименование устарело THEN нет
      выбора первого совпадения и смены чужого объекта; старый путь не используется для записи
      вслепую.
- [x] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [x] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/workspace.md` отражают права, ограничения и способ проверки.

## Checks

- На временной БД проверить пустую организацию, одинаковые имена в двух проектах, Unicode и
  символы поиска, повтор создания, смену пути и границы доступа.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Без каскадного удаления проекта/окружения и без смены org. Не копировать навигацию UI. Клон
— KRL-088, группировка — KRL-089, кластерная сводка — KRL-096.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `GET O/`, `POST O/projects` (панель).

При добавлении создания проектов и окружений обновить также `provisionHelp`
в `commands_provision.go` — это общий текст с KRL-101.

`internal/server/org_handlers.go:122–219` — обзор;
`internal/server/search_handlers.go:27–213` — поиск;
`internal/server/project_handlers.go:69–85` и `internal/server/project_handlers.go:160–169`
— формы; `internal/org/service.go:81–112` — создание; `internal/api/apps.go:201` — только
приложения.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
