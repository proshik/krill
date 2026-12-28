---
id: KRL-102
title: Добавить в krill-cli управление Link и исходящими маршрутами приложений
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-102-cli-link-controls.md
  - internal/krillcli/cli/link*.go
  - internal/krillcli/client/link*.go
  - internal/krillcli/client/client_drift_test.go
  - internal/server/krillcli_client_test.go
  - internal/server/api_link_test.go
  - docs/guides/krill-cli.md
  - docs/guides/agent-api.md
  - docs/guides/link.md
  - docs/internals/agent-api.md
  - docs/internals/agent-api-coverage.md
  - skills/krill-deploy/SKILL.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Закрыть разрыв CLI с десятью операциями KRL-004. Сначала согласовать с владельцем
защищённую передачу одноразового кода между двумя контекстами без участия модели.

## Acceptance

- [ ] WHEN оператор явно выбрал установку THEN CLI читает Link status, меняет role и
      link_host, снимает peer по имени и отдельно забывает пару клиента. Проверять обе
      живые роли и уровень operator через сервер, не полагаться на `can_write`.
- [ ] WHEN владелец подтвердил пару и оба адресата проверены THEN выпуск и погашение
      используют только защищённый канал оператора. Ни код, ни тело запроса не видны в
      argv, stdout, stderr, JSON, истории, журналах и модели. Без канала отказ до выпуска.
- [ ] WHEN ответ потерян или клиент уже связан THEN нет автоматического перевыпуска,
      удаления peer или замены пары; сверить состояние обеих сторон. Для подключения
      используется `link_host:443`, как в API, без подмены адреса ретранслятора.
- [ ] WHEN заменяют destinations или org grants THEN подтверждается полный набор и потери,
      пропуск не означает `[]`, очистка явная. Учитывается rollback gate; после конфликта
      или неизвестного результата перечитать состояние, не перезаписывать его вслепую.
- [ ] WHEN выбрано приложение THEN read показывает saved/offered/pending, а write при живой
      роли admin/owner сохраняет полный egress только после подтверждения возможного
      немедленного эффекта; нет deploy. Нет grant или чужая org — 404.
- [ ] WHEN CLI сопоставлен с REST и MCP THEN тесты фиксируют те же результаты и отказы,
      кроме намеренной защиты кода. Обновлены руководства, матрица, internals и
      `skills/krill-deploy/SKILL.md` с правилами повтора и согласия.

## Checks

- На временной локальной паре relay/client проверить два контекста, одноразовый ввод,
  обрыв и повтор, отсутствие секрета по всем каналам, пустые списки, снятие grant,
  понижение обеих ролей и отказ при активном ingress. Не использовать реальные коды.
- `make test`, `taskmoor validate`.

## Limits / non-goals

Только клиент существующего API, без новых прав write/provision, изменения dial address,
автоподтверждений и публикации кода агенту. Если канал нельзя согласовать, зафиксировать
блокировку, не имитировать паритет. Не повторять traffic, ingress и новые поля KRL-100.

## Context

`internal/krillcli/cli/link.go:11–65` — только traffic и ingress;
`internal/server/server.go:409–419` и `internal/server/api_handlers.go:236–239` — REST;
`internal/mcpsrv/tools.go:176–194` — инструменты; `internal/api/link_operator.go:15–106`
и `internal/api/link.go:257–304` — код, наборы и grant. `skills/krill-deploy/SKILL.md:185–229`
описывает риск повтора. База `78e56cb`, проверено статически, не на паре установок.
