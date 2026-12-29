---
id: KRL-103
title: Запускать штатный серверный Deploy из CLI и видеть реальный результат Reload
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
touches:
  - tasks/KRL-103-cli-remote-deploy.md
  - internal/krillcli/cli/root.go
  - internal/krillcli/cli/deploy.go
  - internal/krillcli/cli/remote_deploy*.go
  - internal/krillcli/cli/write.go
  - internal/krillcli/cli/cli_test.go
  - internal/krillcli/client/api.go
  - internal/krillcli/client/types.go
  - internal/krillcli/client/client_test.go
  - internal/krillcli/client/client_drift_test.go
  - internal/server/krillcli_client_test.go
  - docs/guides/krill-cli.md
  - docs/guides/agent-api.md
  - docs/internals/agent-api.md
  - docs/internals/agent-api-coverage.md
  - skills/krill-deploy/SKILL.md
harness: any
reviews: {spec: 0, code: 2}
created: "2026-12-28"
---

## Goal

Вызвать обычный серверный Deploy без локальной сборки и отличить его от Reload,
который для остановленного приложения тоже может поставить деплой в очередь.

## Acceptance

- [x] WHEN явно выбрано приложение вне проекта без Docker и Git THEN отдельный режим CLI
      запускает сохранённый источник, включая Dockerfile с кешем или image без смены тега.
      Необязательный tag только для image, без вычисления из Git, push или смены репозитория.
- [x] WHEN сервер отвечает на Reload THEN CLI различает `action:restart` и `action:deploy`,
      сохраняет ID последнего и не заявляет, что приложение уже запущено. Результаты
      доступны в JSON; принятое задание можно проследить до итога, включая settling.
- [x] WHEN недостаточны уровень write и живая роль admin/owner, цель чужая, очередь занята
      или ответ потерян THEN CLI различает отказ в доступе, 404, 409, 503 с Retry-After и
      неизвестный исход; не повторяет неоднозначный POST и не обходит ограничения ingress.
- [x] WHEN сравниваются обычные Deploy и Reload через REST, MCP и CLI THEN совпадают
      эффекты, идентификаторы соответствуют своим попыткам; тесты, руководства, матрица,
      internals и `skills/krill-deploy/SKILL.md` различают два режима доставки.

## Checks

- На изолированном локальном Krill с временным Swarm вызвать собранный CLI из пустого
  каталога для image и Dockerfile, повторить Reload на запущенном и остановленном сервисе.
  Проверить отказ read, понижение роли, коллизию, обрыв и штатный `deploy --dry-run`.
- `make test`, `taskmoor validate`.

## Limits / non-goals

Не менять стандартный локальный `deploy`/`up`, права write/provision, очередь или сервер.
Специальный REST Deploy при fixed ingress остаётся отдельным ограниченным контрактом,
не включать его в MCP и не выдавать за обычный. Не заменять KRL-014, KRL-015 и KRL-025.

## Context

`internal/krillcli/cli/deploy.go:60–99` и `internal/krillcli/deployflow/up.go:139–179` —
проверки до отправки; `internal/api/actions.go:38–90` и `internal/api/actions.go:120–160`
— серверные варианты. `internal/krillcli/client/api.go:224–225` отбрасывает ответ,
`internal/krillcli/cli/write.go:34–56` печатает один исход. База `78e56cb`; живой прогон
не выполнялся.

## Verification notes

The stock-only backups read is a preflight check, not an atomic mode fence.
The Deploy and Reload submissions and the stock probe report `Retry-After` on
503. One earlier compatibility check is outside this task: for a path such as
`' Team/prod/web'`, `SupportsExactRefs` (`internal/krillcli/client/compat.go:38`)
discards `Retry-After` if `whoami` itself returns 503. Verified for both commands:
no POST is sent. Keep the shared KRL-106 check rather than bypassing it or
duplicating its routing logic here.
