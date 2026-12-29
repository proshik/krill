---
id: KRL-079
title: Показывать логические БД, диагностику PostgreSQL и снимать связи с приложениями
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
touches:
  - tasks/KRL-079-logical-db-links-api.md
  - internal/api/logical_db*.go
  - internal/api/data_services.go
  - internal/server/api_routes_data.go
  - internal/server/api_handlers.go
  - internal/server/api_handlers_test.go
  - internal/server/api_logical_db*.go
  - internal/dbservice/provision.go
  - internal/dbservice/connstats*_test.go
  - internal/server/db_handlers.go
  - internal/server/db_link_handlers.go
  - internal/server/env_pages.go
  - internal/api/config.go
  - internal/database/queries/db_links.sql
  - internal/database/gen/db_links.sql.go
  - internal/database/queries/logical_databases.sql
  - internal/database/gen/logical_databases.sql.go
  - internal/mcpsrv/tools_data.go
  - internal/mcpsrv/logical_db*.go
  - internal/krillcli/cli/commands_data.go
  - internal/krillcli/cli/logical_db*.go
  - internal/krillcli/client/logical_db*.go
  - internal/server/krillcli_logical_db*_test.go
  - docs/internals/databases.md
  - docs/internals/agent-api/data.md
  - docs/guides/agent-api/data.md
  - skills/krill-deploy/references/data.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Отличать ресурс окружения от его сервера и безопасно отключать конкретную инъекцию
переменной, не удаляя базу.

Согласовано с владельцем 2026-12-29 до реализации. В штатном режиме список БД окружения
(включая непривязанные), карточка с потребителями и связи приложения без значений требуют
`read` и действующего членства (`member` или выше). Статистика PostgreSQL и снятие одной
связи требуют `operator` и одновременно действующих прав admin/owner организации и
instance admin. Снятие — только с явным подтверждением, без удаления БД и без изменения
работающего сервиса до следующего deploy. Для новых и ранее выданных токенов без перевыпуска
действуют одинаковые правила: все четыре уровня получают три чтения метаданных, `write` и
`provision` не получают новых административных прав. Выдача токенов, права панели, создание
БД и связей, списки разрешений fixed и return-only не меняются.

## Acceptance

- [x] WHEN запрошен список или карточка THEN видны в том числе непривязанные базы, сервер и
      потребители; статистика бюджета подключений и advisory locks доступна только
      действующему администратору с разрешённым уровнем, недоступность не равна нулю.
- [x] WHEN по приложению запрошены связи THEN видны устойчивый ID, переменная, поле и цель для
      logical DB и server без значений; подтверждённый unlink меняет только выбранную связь и
      pending, не запуская deploy.
- [x] WHEN переменная уже перепривязана или база одновременно удаляется THEN проверяются
      цепочка и актуальная привязка под блокировкой, повтор не удаляет новую связь, конфликт
      не меняет env.
- [x] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [x] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/data.md` отражают права, ограничения и способ проверки.

## Checks

- На временном Postgres удержать advisory lock, проверить доступ разных ролей, два окружения,
  повтор unlink и следующий deploy; отдельно проверить связь Redis.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Без DROP, паролей, текста запросов и произвольного SQL. Создание базы и связи уже есть,
недостающие команды — KRL-101. Бакеты — KRL-080.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `GET E/databases` (панель).

Для статистики подключить `dbsvc.ConnectionStats` через группу данных: отсутствие
исполнителя не означает нулевую нагрузку. Для операций по приложению сохранять общий
`apiVerbs`/`SplitAppRef`, не переносить путь формы с linkID как второй суффикс.

`internal/server/db_handlers.go:136–223` — детали и статистика;
`internal/server/db_link_handlers.go:121–141` — снятие; `internal/api/provision.go:98–112` —
создание; `internal/api/config.go:104–109` — чтение.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
