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
  - internal/api/logs.go
  - internal/server/api_handlers.go
  - internal/server/api_middleware.go
  - internal/server/api_*deploy*.go
  - internal/deploy/applied.go
  - internal/deploy/deployer.go
  - internal/deploy/release.go
  - internal/deploy/release_ingress_test.go
  - internal/deploy/store.go
  - internal/database/queries/deployments.sql
  - internal/database/gen/deployments.sql.go
  - internal/database/gen/querier.go
  - internal/mcpsrv/**
  - internal/krillcli/**
  - docs/internals/agent-api.md
  - docs/internals/deploy.md
  - skills/krill-deploy/SKILL.md
harness: any
reviews: {spec: 0, code: 1}
created: "2026-12-24"
---

## Goal

Применять уже сохранённые настройки на текущем образе и возвращаться к
конкретному деплою из истории без кнопок панели.

## Acceptance

- [x] REST, MCP и krill-cli вызывают то же `Apply settings`, что UI: текущий
      digest, без pull/build. Различимы отсутствие изменений, смена цели,
      остановленное приложение, необходимость полного деплоя и занятая очередь.
- [x] Откат указывает точный deployment ID своего приложения. Ответ и CLI
      описывают, что именно применится из истории и что не восстановится:
      настройки, env, данные тома и схема БД не обещаются сверх фактического
      поведения штатного отката. Некорректная или чужая цель отклоняется.
- [x] Принятые операции возвращают deployment ID; результат читается штатным
      статусом. Повтор запроса не запускает второй rollout; обычные права API
      и запреты активного ingress сохраняются.

## План

1. Обязательный `expected_latest_deployment_id` (0 для пустой истории):
   сравнить с последней созданной попыткой под `admitMu` до создания новой.
   Старый ID отклоняется, даже если принятый деплой уже завершился ошибкой.
   Использовать существующую таблицу, без миграции; историю выдавать по ID.
2. Подключить обе операции к штатным методам очереди через общий API service;
   не менять UI и обычный deploy. REST и MCP возвращают ID; CLI отправляет
   явную предпосылку и не обновляет её автоматически. Сохранить запрет в
   установленном ingress, не расширяя его список разрешённых операций.
3. Проверить паритет REST и UI, rollback выбранного релиза, права, коды отказов,
   повтор, ingress и CLI; обновить internals и скилл, выполнить `make test`,
   `taskmoor validate` и одно независимое локальное ревью. Без продакшена.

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
Сравнение выполнено на одном приложении в тесте с PostgreSQL и двойником
Swarm; также проверены реальные HTTP-адаптеры REST/MCP и собранный CLI на
loopback. Активный ingress проверен через установленный REST-роутер и
запрет в MCP-сервисе. Совместный сценарий после объединения с KRL-052
проверяется отдельно; общий стенд и production не использовались.
