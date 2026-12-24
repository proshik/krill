---
id: KRL-056
title: Диагностировать состояние Link ingress через API
kind: feature
status: backlog
priority: 2
component: krill
depends_on: [KRL-005, KRL-052]
touches:
  - tasks/KRL-056-ingress-diagnostics-api.md
  - cmd/krill/ingress*.go
  - internal/api/*ingress*.go
  - internal/server/server.go
  - internal/server/*ingress*.go
  - internal/traefik/ingress_installed*.go
  - internal/mcpsrv/**
  - internal/krillcli/**
  - docs/internals/agent-api.md
  - docs/internals/networking.md
harness: any
reviews: {spec: 0, code: 1}
created: "2026-12-24"
---

## Goal

Установить без SSH, почему webhook идёт или не идёт через Link, и кому сейчас
принадлежит шлюз. API работает и в штатном, и в активном ingress-режиме.

## Acceptance

- [ ] REST, MCP и krill-cli показывают оператору на relay резерв хоста и peer;
      на клиенте — выбранный домен, фазу владения шлюзом, свежесть подтверждения
      и состояние допуска с категорией причины. Отсутствующие или устаревшие
      сведения — `unknown`, а не `healthy`; успешный локальный статус не означает
      подтверждённую работу публичных DNS/TLS.
- [ ] Нет ключей, сырых журналов или секретов в ответе; обычный org-токен не
      видит сведения инстанса. Диагностика не меняет состояние и не продлевает
      допуск.

## Checks

- Изолированный relay и клиент: снять API-статус до подтверждения, при активном
  ingress, после потери подтверждения и после возврата; сверить его со штатным
  `krill ingress status` и фактическим HTTPS-запросом. Проверить отказ без прав.
- `make test`.

## Limits / non-goals

Без удалённого переключения шлюза, смены резервов и управления DNS.

## Context

Текущее состояние доступно через локальный `ingressStatus`
(`cmd/krill/ingress.go:414`), а операторский `GET /link` не описывает ingress
(`internal/api/link.go:35`). В сессии Pacer webhook сверяли режим, резервы и
возврат на хосте. Новый API ещё не проверен.
