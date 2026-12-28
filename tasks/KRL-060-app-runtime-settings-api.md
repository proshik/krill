---
id: KRL-060
title: Сохранять тома, порты, healthcheck и несколько env-переменных приложения через API
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
touches:
  - tasks/KRL-060-app-runtime-settings-api.md
  - internal/api/*config*.go
  - internal/api/*env*.go
  - internal/api/actions*.go
  - internal/server/server.go
  - internal/server/api_handlers.go
  - internal/server/api_*settings*.go
  - internal/server/*advanced*.go
  - internal/server/*port*.go
  - internal/server/*volume*.go
  - internal/server/*env*.go
  - internal/deploy/*config*.go
  - internal/mcpsrv/**
  - internal/krillcli/**
  - docs/internals/agent-api.md
  - docs/internals/agent-api-coverage.md
  - docs/internals/deploy.md
  - docs/guides/agent-api.md
  - docs/guides/krill-cli.md
  - skills/krill-deploy/SKILL.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-24"
---

## Goal

Подготовить сохранённую конфигурацию приложения из автоматизации; применять её
отдельным действием, как в панели.

## Acceptance

- [x] REST, MCP и krill-cli сохраняют поддерживаемые панелью настройки томов,
      опубликованных портов и healthcheck через общие правила UI/API, сохраняя
      незатронутые настройки. Для env доступна атомарная правка нескольких
      переменных без необходимости читать значения. Невалидная правка не
      сохраняет частичный результат; конфликт с новой ревизией виден вызывающему.
- [x] Сохранение не запускает деплой. В `app config` видно, есть ли pending
      changes; значения env и команда healthcheck не возвращаются и не логируются.
      Ресурс проверяется по организации; конфликты портов и ограничения активного
      ingress сохраняются. Отсоединение тома не уничтожает данные.

## Checks

- Сверить сохранённые и применённые настройки с UI; проверить порт за пределами
  диапазона и конфликт с соседним ресурсом, атомарный отказ env, параллельные
  изменения, отсутствие секретов и отсутствие автоматического деплоя.
- `make test`.

## Limits / non-goals

Без удаления данных, чтения секретов, произвольного exec, настройки registry,
исходников или остальных разделов панели. Отдельное применение — KRL-058.
Spec review уточняет состав изменений и ограничения по каждому типу настроек.

## Границы реализации

`saveEnv`, `saveAdvanced` и `savePlacement` находятся в `internal/server/app_handlers.go`,
а не в разрешённых `*env*.go` и `*advanced*.go`. Формы и их обработчики не меняются:
ревизия защищает условную запись API после изменений из панели, не наоборот.
Уже открытая форма панели не передаёт ревизию и остаётся полной заменой раздела.
Проверки портов БД и метрик находятся в `db_instance_handlers.go` и `metrics_handlers.go`
вне `touches`, как и создание ссылок в `db_link_handlers.go`, `bucket_handlers.go`
и `api_provision.go`. Общая синхронизация подключается в разрешённом `server.go`
на маршрутах панели и при регистрации провижионера.

## Context

Текущий API читает конфигурацию и изменяет по одной переменной
(`internal/server/api_handlers.go:201,217`; `internal/api/actions.go:294`).
Расширенные настройки и тома сохраняются через UI (`internal/server/server.go:624–632`).
Это следующий слой паритета: потребность в каждом дополнительном поле отдельно
не подтверждена реальным API-прогоном.
