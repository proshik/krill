---
id: KRL-053
title: Управлять обновлением и откатом Krill через API
kind: feature
status: backlog
priority: 2
component: krill
depends_on: [KRL-043]
touches:
  - tasks/KRL-053-instance-update-api.md
  - cmd/krill/main.go
  - internal/selfupdate/**
  - internal/api/*update*.go
  - internal/server/server.go
  - internal/server/*update*.go
  - internal/mcpsrv/**
  - internal/krillcli/**
  - docs/install.md
  - docs/internals/agent-api.md
  - docs/internals/operations.md
  - skills/krill-deploy/SKILL.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-24"
---

## Goal

Проверять релиз, обновлять сам Krill и откатывать бинарник без Settings → Updates.

## Acceptance

- [x] REST, MCP и krill-cli показывают текущую и доступную версии, цель отката,
      состояние и причины запрета. Установка принимает точный ожидаемый тег,
      откат — ожидаемую предыдущую версию. Изменившаяся цель не подменяется молча.
- [x] Панель и API используют один штатный updater с проверками совместимости,
      занятости и маркером KRL-043. Если нужен установщик, ответ содержит
      `installer_required`, и обновление не запускается.
- [x] Для живого администратора инстанса с операторским токеном принятие операции
      возвращает её ID. Повтор того же запроса не запускает второй перезапуск;
      после переподключения по ID виден подтверждённый результат либо явная
      неопределённость, а не успех по одной версии. Права проверяются на каждом
      запросе; обычный токен деплоя не даёт доступа.

## Checks

- На изолированном Linux/systemd стенде: обновление через API с разрывом соединения,
  повтор запроса, восстановление статуса по ID и штатный откат. Проверить отказ
  для занятого инстанса, сменившейся цели, отмеченного релиза и отозванных прав.
- `make test`.

## Limits / non-goals

Без произвольных URL и команд, установки через `install.sh` из API или
выкатки на прод. Снимок состояния управляется отдельно в KRL-054;
этот API не отключает существующий бэкап перед обновлением.

## Context

В сессии v0.19.0 запуск и подтверждение обновления делали через Chrome.
На базе `d757d0d` штатный updater был доступен из панели, но не из API.
Контракт повторов и восстановления по UUID: `docs/internals/agent-api.md`,
раздел Instance updates. Согласование с ручным запуском установщика: `docs/install.md`.
