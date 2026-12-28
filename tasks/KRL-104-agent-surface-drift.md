---
id: KRL-104
title: Ловить расхождения панели, REST, MCP, CLI и матрицы покрытия
kind: chore
status: backlog
priority: 3
component: krill
depends_on: []
touches:
  - tasks/KRL-104-agent-surface-drift.md
  - internal/server/api_coverage_test.go
  - internal/server/krillcli_client_test.go
  - internal/server/client_ingress_http_test.go
  - internal/mcpsrv/server_test.go
  - internal/krillcli/cli/coverage_test.go
  - internal/krillcli/client/client_drift_test.go
  - docs/internals/agent-api-coverage.md
  - docs/internals/agent-api.md
  - docs/guides/agent-api.md
  - docs/guides/krill-cli.md
  - skills/krill-deploy/SKILL.md
harness: any
reviews: {spec: 0, code: 1}
created: "2026-12-28"
---

## Goal

Проверять, что каждое прикладное действие и каждый клиент учтены. Ловить новый пробел,
даже если общее число операций осталось тем же. Проверка должна работать до закрытия серии.

## Acceptance

- [x] WHEN запускается проверка THEN она сопоставляет методы и пути реального роутера,
      включая подмаршруты apps и отдельные mount, с `tools/list` и деревом команд Cobra.
      Динамические updates, state backup и ingress не теряются за общим реестром или `*`.
- [x] WHEN действие есть только на части поверхностей THEN оно допускается лишь с точным
      владельцем открытого пробела либо явной причиной исключения. Локальные команды,
      cookie-формы входа и служебные провайдеры не считаются удалёнными действиями.
- [x] WHEN меняется метод, исчезает команда, добавляется действие панели или меняются поля
      ответа THEN тест указывает конкретное расхождение; отдельные примеры проверяют
      роли и эффекты, а не только имена. Мёртвая ссылка на карточку не проходит.
- [x] WHEN работают stock, fixed ingress, return-only или выключен Agent API THEN проверены
      свои наборы и реальные отказы, включая специальный REST-only Deploy, 404 чужой org,
      потерю прав в MCP, запрет повышения write/provision и обе роли operator.
- [x] WHEN описано обновление контракта THEN матрица, internals, руководства и
      `skills/krill-deploy/SKILL.md` показывают одно действие на всех доступных поверхностях;
      в тестах явно отмечены текущие исключения и отдельный порядок их пересмотра.

## Checks

- На локальных тестовых серверах с временной БД получить списки инструментов, вызвать
  реальные обработчики и собранный CLI. Отрицательными фикстурами доказать обнаружение
  пропавшей команды, замены одного tool другим и лишнего разрешения при ingress.
- `make test`, `taskmoor validate`.

## Limits / non-goals

Не генерировать новые права или операции из списка маршрутов, не менять продукт и CI.
Не заменять проверки поведения сравнением строк исходников, не считать тест live-приёмкой.

## Context

`internal/server/server.go:406–457`, `internal/server/api_handlers.go:197–261`,
`internal/server/api_ingress.go:21–80`, `internal/server/client_ingress_provider.go:78–90` —
разные точки регистрации. `internal/mcpsrv/tools.go:149–208` и `internal/mcpsrv/server.go:56–85`
— разные наборы инструментов. `internal/krillcli/cli/root.go:159–184` — корень команд.
Уже есть `internal/krillcli/client/client_drift_test.go:27`, `internal/mcpsrv/server_test.go:36`
и `internal/server/krillcli_client_test.go:19`; не дублировать их. На `78e56cb` проверены только
исходники, исполняемый контроль всей матрицы не проверен.
