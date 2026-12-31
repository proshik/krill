---
id: KRL-090
title: Управлять членством существующих пользователей без повышения собственных прав
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-090-org-members-api.md
  - internal/api/members*.go
  - internal/server/api_routes_workspace.go
  - internal/server/api_members*.go
  - internal/server/org_handlers.go
  - internal/server/account_handlers.go
  - internal/server/api_token_handlers.go
  - internal/server/api_token_handlers_test.go
  - internal/server/org_handlers_test.go
  - internal/server/account_handlers_test.go
  - internal/server/redesign_pages_test.go
  - internal/server/api_coverage_test.go
  - internal/server/member*.go
  - internal/api/identity_test.go
  - internal/api/identity_integration_test.go
  - internal/api/update_test.go
  - internal/server/mcp_mount_test.go
  - internal/server/krillcli_workspace_test.go
  - internal/server/api_workspace_grant_test.go
  - internal/server/api_logical_db_guards_test.go
  - internal/server/app_rbac_test.go
  - internal/server/api_link_test.go
  - internal/server/api_logical_db_test.go
  - internal/server/api_notifications_test.go
  - internal/server/api_placement_clients_test.go
  - internal/server/api_resources_clients_test.go
  - internal/server/api_systems_grant_test.go
  - internal/server/api_systems_graph_test.go
  - internal/server/krillcli_autodeploy_test.go
  - internal/server/krillcli_db_instances_test.go
  - internal/server/krillcli_destinations_test.go
  - internal/server/krillcli_link_controls_test.go
  - internal/server/krillcli_link_inventory_test.go
  - internal/server/krillcli_logical_db_test.go
  - internal/server/krillcli_monitoring_test.go
  - internal/server/krillcli_operator_test.go
  - internal/server/krillcli_provision_test.go
  - internal/server/krillcli_sources_test.go
  - internal/server/krillcli_state_backup_settings_test.go
  - internal/server/link_ingress_diagnostics_test.go
  - internal/server/client_ingress_http_test.go
  - internal/server/krillcli_link_mutations_linux_test.go
  - internal/server/krillcli_link_pair_linux_test.go
  - internal/server/krillcli_db_instances_swarm_test.go
  - internal/server/krillcli_domain_paths_test.go
  - cmd/krill/ingress_operations_test.go
  - internal/database/queries/api_tokens.sql
  - internal/database/gen/api_tokens.sql.go
  - internal/database/migrations/000075_member_access_revocation.up.sql
  - internal/database/migrations/000075_member_access_revocation.down.sql
  - internal/web/templates/members.templ
  - internal/web/templates/members_templ.go
  - internal/web/templates/api_tokens.templ
  - internal/web/templates/api_tokens_templ.go
  - internal/web/templates/account_password.templ
  - internal/web/templates/account_password_templ.go
  - internal/web/templates/member_join*.templ
  - internal/web/templates/member_join*_templ.go
  - internal/web/i18n/en.go
  - internal/web/i18n/ru.go
  - docs/internals/agent-api.md
  - docs/internals/code-map.md
  - docs/guides/agent-api.md
  - internal/org/service.go
  - internal/api/identity.go
  - internal/database/queries/members.sql
  - internal/database/gen/members.sql.go
  - internal/mcpsrv/tools_workspace.go
  - internal/mcpsrv/members*.go
  - internal/krillcli/cli/commands_workspace.go
  - internal/krillcli/cli/members*.go
  - internal/krillcli/client/members*.go
  - internal/server/krillcli_members*_test.go
  - docs/internals/security.md
  - docs/internals/agent-api/workspace.md
  - docs/guides/agent-api/workspace.md
  - skills/krill-deploy/references/workspace.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Дать ограниченный контракт для состава текущей организации, не превращая приложение с
токеном в администратора всей установки.

Согласовано: только штатный режим. Владелец вручную добавляет `members:read` или
`members:manage` новому `read` PAT на 30/90 дней через защищённую панель; старые PAT
не получают новых прав. Список требует живого admin/owner, управление — живого owner.
Добавление принимает согласие существующего пользователя по заявке на конкретные
организацию и роль; смена роли и удаление требуют ID, версию и подтверждение. Панель
сохраняет отдельные человеческие операции bootstrap и управления владельцами.
Отзыв PAT и заявок при удалении и отзыв повышенных PAT при смене роли выполняются
в PostgreSQL, в том числе после отката бинарника. Обычные read PAT при смене роли
и доступ к другим организациям не затрагиваются.

## Acceptance

- [x] WHEN владелец одобрил конкретные полномочия для членства THEN доступен минимальный
      список участников; добавление существующего пользователя, смена member/admin и удаление
      требуют отдельного допуска и подтверждения цели, без выдачи существования чужой учётной
      записи.
- [x] WHEN попытались повысить себя, изменить владельца, удалить последнего владельца или
      использовать доступ после понижения THEN отказ под блокировкой, включая конкурирующие
      изменения и уже открытую сессию MCP.
- [x] WHEN запись повторена после изменения членства THEN свежая идентичная цель не дублирует
      участника, устаревший запрос не затрагивает повторно добавленного человека; отзыв
      членства прекращает доступ.
- [x] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [x] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/workspace.md` отражают права, ограничения и способ проверки.

## Checks

- На временной БД смоделировать две организации, повторную регистрацию членства, гонку ролей и
  обращение старой MCP-сессии; проверить одинаковую защиту от перечисления аккаунтов.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Не создавать организацию или аккаунт, не выпускать временный пароль, не делегировать owner
или instance admin, не менять личный пароль. Токен приложения не получает эти права
автоматически. KRL-031 решает другую задачу.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `GET O/members` (панель).

`internal/server/org_handlers.go:243–299` — участники и временный пароль;
`internal/server/org_handlers.go:314–409` — проверки и последний владелец;
`internal/api/identity.go:55–66` — уровни токена.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
