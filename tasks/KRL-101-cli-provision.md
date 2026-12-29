---
id: KRL-101
title: Вызывать четыре существующие операции provision из krill-cli
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
touches:
  - tasks/KRL-101-cli-provision.md
  - internal/krillcli/cli/commands_provision.go
  - internal/krillcli/cli/provision*.go
  - internal/krillcli/client/provision*.go
  - internal/server/krillcli_provision*_test.go
  - internal/server/api_provision_test.go
  - docs/guides/agent-api/provision.md
  - docs/internals/agent-api/provision.md
  - skills/krill-deploy/references/provision.md
harness: any
reviews: {spec: 0, code: 2}
created: "2026-12-28"
---

## Goal

Создавать из собранного CLI те же ресурсы, что через REST и MCP, без локального
проекта, Docker и ручного составления запросов. Использовать действующий контракт provision.

## Acceptance

- [ ] WHEN указаны проект, окружение и существующий сервер PostgreSQL THEN CLI создаёт
      логическую БД с необязательными db_name и username, не экземпляр и не пароль в выводе.
- [ ] WHEN создают приложение из образа THEN передаются порт, тег, необязательные реестр
      и первичный домен; нет сборки или deploy. Отдельная команда добавляет домен с путями
      и exposure, отличая пропущенный TLS от false на общем хосте.
- [ ] WHEN добавляют DB link THEN поддержаны логическая БД своего окружения или допустимый
      сервер организации, поле, схема и имя переменной; результат не содержит её значения.
- [ ] WHEN повторены те же данные THEN получен прежний ID и `created:false`; расхождение —
      конфликт без подбора нового имени. Уровня write недостаточно, нужны provision и живая
      роль admin/owner либо действующий operator. Чужая цель — 404, активный ingress — отказ.
- [ ] WHEN тесты сравнивают все четыре команды с REST и MCP THEN совпадают поля, ошибки
      и эффекты; `--json` не смешан с диагностикой, руководства, матрица, internals и
      `skills/krill-deploy/references/provision.md` показывают повтор и подтверждение публичного доступа.

## Checks

- На изолированном локальном Krill с временной PostgreSQL выполнить все четыре команды,
  повторить через другой транспорт, проверить сохранённые ресурсы и отсутствие деплоя.
  Проверить неоднозначный путь, понижение роли, 409 и вывод без секретов.
- `make test`, `taskmoor validate`.

## Limits / non-goals

Не менять права, API, ограничения ingress или обработку коллизий. Не добавлять удаление,
Dockerfile, bucket links и загрузку образа. KRL-014 проверяет provision и CI на реальной
установке; KRL-015 и KRL-025 относятся к доставке образа.

## Context

Регистрация и подсказки корня, `apps` и `init` — `commands_provision.go`. Все четыре строки
матрицы и оба клиента описаны в разделе `provision`, не в разделе диагностики БД.

`internal/api/provision.go:38–112` — входы и результаты; `internal/server/api_handlers.go:453–532`
и `internal/mcpsrv/tools_data.go:3–9` — четыре существующих адаптера.
`internal/krillcli/cli/commands_provision.go:5–14` регистрирует только локальный `init`.
Сверено по коду; сквозной прогон новых команд не выполнялся.
