---
id: KRL-058
title: Применять настройки приложения и откатывать деплой через API
kind: feature
status: backlog
priority: 2
component: krill
depends_on: []
touches:
  - tasks/KRL-058-app-apply-rollback-api.md
  - internal/api/actions*.go
  - internal/server/api_handlers.go
  - internal/server/api_*deploy*.go
  - internal/server/pending.go
  - internal/server/deployment_handlers.go
  - internal/deploy/*rollback*.go
  - internal/mcpsrv/**
  - internal/krillcli/**
  - docs/internals/agent-api.md
  - docs/internals/deploy.md
harness: any
reviews: {spec: 0, code: 1}
created: "2026-12-24"
---

## Goal

Применять уже сохранённые настройки на текущем образе и возвращаться к
конкретному деплою из истории без кнопок панели.

## Acceptance

- [ ] REST, MCP и krill-cli вызывают то же `Apply settings`, что UI: текущий
      digest, без pull/build. Различимы отсутствие изменений, смена цели,
      остановленное приложение, необходимость полного деплоя и занятая очередь.
- [ ] Откат указывает точный deployment ID своего приложения. Ответ и CLI
      описывают, что именно применится из истории и что не восстановится:
      настройки, env, данные тома и схема БД не обещаются сверх фактического
      поведения штатного отката. Некорректная или чужая цель отклоняется.
- [ ] Принятые операции возвращают deployment ID; результат читается штатным
      статусом. Повтор запроса не запускает второй rollout; обычные права API
      и запреты активного ingress сохраняются.

## Checks

- Сравнить UI и API на одном приложении с pending settings; подтвердить
  неизменность digest и отсутствие pull/build. Успешный откат на выбранный ID
  и отказы для несвоего ID, read-токена и конфликтующего перехода.
- `make test`.

## Limits / non-goals

Без нового rollback-движка, восстановления томов, миграций или ослабления
ограничений KRL-052. Не дублировать уже существующий `deploy`.

## Context

UI вызывает `EnqueueApplySettings` (`internal/server/pending.go:81,102`) и
`rollbackApp` (`internal/server/deployment_handlers.go:132`). Обычный API знает
`deploy`, но не эти действия (`internal/server/api_handlers.go:209–222`).
Паритет через новый API пока не проверен.
