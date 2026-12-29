---
id: KRL-080
title: Управлять бакетами окружения и связями приложений
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-080-buckets-links-api.md
  - internal/api/buckets*.go
  - internal/api/data_services.go
  - internal/server/api_routes_data.go
  - internal/server/api_handlers.go
  - internal/server/api_handlers_test.go
  - internal/server/api_buckets*.go
  - internal/database/queries/db_links.sql
  - internal/database/gen/db_links.sql.go
  - internal/server/bucket_handlers.go
  - internal/server/env_pages.go
  - internal/dbservice/s3.go
  - internal/api/config.go
  - internal/database/queries/s3_buckets.sql
  - internal/database/gen/s3_buckets.sql.go
  - docs/guides/buckets.md
  - internal/mcpsrv/tools_data.go
  - internal/mcpsrv/buckets*.go
  - internal/krillcli/cli/commands_data.go
  - internal/krillcli/cli/buckets*.go
  - internal/krillcli/client/buckets*.go
  - internal/server/krillcli_buckets*_test.go
  - docs/internals/databases.md
  - docs/internals/agent-api/data.md
  - docs/guides/agent-api/data.md
  - skills/krill-deploy/references/data.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Перечислять и открывать бакеты, создавать новый либо подключать существующий на управляемом
S3 и назначать отдельные поля приложению.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN выбраны окружение, сервер и имя THEN создание даёт отдельную политику и ключ,
      импорт проверяет доступ через одобренный ввод вне агента; повтор не перехватывает
      существующий бакет или пользователя.
- [ ] WHEN привязаны endpoint, имя бакета, ключи или регион THEN видны только поле,
      переменная, цель и потребители; подтверждённое снятие одной связи оставляет данные и
      прочие назначения, изменение применяется отдельно.
- [ ] WHEN бакет в другом окружении, имя занято, переменная конфликтует с env, метриками или
      DB link либо импорт оборвался THEN нет подмены, утечки или удаления чужих объектов;
      устаревший unlink не затрагивает новую связь.
- [ ] WHEN объект вне организации токена или нарушена цепочка родителей THEN при достаточном
      уровне — 404; недостаточный уровень или утрата живой роли admin/owner блокируют запись
      до поиска объекта, включая открытую MCP-сессию.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/data.md` отражают права, ограничения и способ проверки.

## Checks

- На временном S3 создать и импортировать разные бакеты, проверить границу политики, повтор,
  ошибку доступа и ссылки до и после deploy без печати ключей. KRL-009 остаётся отдельной
  приёмкой.
- На локальном изолированном сервере с тестовой PostgreSQL сопоставить REST, MCP и собранный
  krill-cli по данным и ошибкам; проверить отзыв роли, чужой ID и отказ при активном ingress.
- После изменения SQL — `make generate`. `make test`, `taskmoor validate`.

## Limits / non-goals

Без root-ключей в bucket links, выдачи ключей, очистки данных и удаления бакетов. Не
открывать импорт до согласования безопасного канала. Ротация — KRL-081.
Не расширять автоматически права `write`/`provision`. Не расширять список разрешений
активного ingress. Не возвращать и не журналировать секреты.

## Context

В матрице — `POST E/buckets` (панель).

`internal/server/bucket_handlers.go:83–142` — создание и импорт;
`internal/server/bucket_handlers.go:230` и `internal/server/bucket_handlers.go:530–643` —
детали и ссылки; `internal/dbservice/s3.go:165–236` — управление через mc.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
