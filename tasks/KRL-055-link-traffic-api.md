---
id: KRL-055
title: Показывать фактический трафик Krill Link через API
kind: feature
status: backlog
priority: 2
component: krill
depends_on: [KRL-004]
touches:
  - tasks/KRL-055-link-traffic-api.md
  - internal/link/*traffic*.go
  - internal/api/*link*.go
  - internal/server/api_*link*.go
  - internal/server/server.go
  - internal/mcpsrv/**
  - internal/krillcli/**
  - docs/internals/agent-api.md
  - docs/internals/networking.md
harness: any
reviews: {spec: 0, code: 1}
created: "2026-12-24"
---

## Goal

Установить по двум API-замерам, шёл ли трафик конкретного приложения через
ретранслятор, не читая счётчики со страницы Link в Chrome.

## Acceptance

- [x] REST, MCP и krill-cli возвращают оператору счётчики по peer, приложению и
      назначению из штатного источника Link: направление байтов, время замера и
      идентификатор набора счётчиков, позволяющий распознать сброс. Ноль,
      отсутствующие данные и агрегированные данные различимы.
- [x] Ответы ограничены по объёму и не выдают ключи, содержимое трафика или данные
      других организаций обычному org-токену. Операторские права проверяются
      повторно на каждом запросе.

## Checks

- На изолированном paired Link снять два замера вокруг запроса к тестовому HTTPS
  endpoint: растут значения нужной пары приложение/назначение, не соседней.
  Проверить перезапуск/сброс, отсутствие детализации и отказ без права оператора.
- `make test`.

## Limits / non-goals

Без долговременного хранения метрик, записи пакетов и утверждения, что прирост
доказывает обработку конкретной команды Telegram. Настройку egress не менять.

## Context

В сессии Pacer long polling прохождение трафика подтвердили повторными снимками
страницы Link. `LinkStatus` и `AppLinkStatus` не возвращают байты
(`internal/api/link.go:35,242`); счётчики уже есть в `internal/link/traffic.go:27,86`.

## Verification

- `TestPairedLinkTrafficThroughAgentSurfaces` (`-tags=integration`, Colima):
  HTTPS через реальную пару Link и локальный тестовый gateway; REST, MCP и
  собранный CLI читают одну серию. Оба направления выросли, соседний сервис
  не изменился. 257-я серия ушла в отдельный peer overflow. Перезапуск relay
  сменил ID набора и вернул пустую детализацию. CLI без прав вышел с кодом 6.
- `TestTrafficSnapshotSeparatesDetailAndOverflow`: отдельный глобальный
  overflow, измеренный ноль и отсутствующая строка. `TestLinkTrafficUsesLiveOperatorRights`:
  отказ REST и уже открытой MCP-сессии после потери любой из двух нужных ролей.
- `make test` с Colima — успешно. Реальный стенд и production не использовались.
