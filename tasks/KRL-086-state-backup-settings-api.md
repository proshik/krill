---
id: KRL-086
title: Настраивать автоматические копии состояния Krill и видеть историю
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
needs_person: true
touches:
  - tasks/KRL-086-state-backup-settings-api.md
  - internal/api/state_backup*.go
  - internal/api/service.go
  - internal/server/server.go
  - internal/server/api_state_backup*.go
  - internal/server/statebackup_handlers.go
  - internal/server/statebackup_api.go
  - internal/statebackup/settings.go
  - internal/statebackup/service.go
  - internal/api/statebackups.go
  - docs/guides/krill-backups.md
  - internal/mcpsrv/tools.go
  - internal/mcpsrv/state_backup*.go
  - internal/mcpsrv/server_test.go
  - internal/krillcli/cli/root.go
  - internal/krillcli/cli/state_backup*.go
  - internal/krillcli/client/state_backup*.go
  - internal/krillcli/client/client_drift_test.go
  - internal/server/krillcli_client_test.go
  - docs/internals/operations.md
  - docs/internals/agent-api.md
  - docs/internals/agent-api-coverage.md
  - docs/guides/agent-api.md
  - docs/guides/krill-cli.md
  - skills/krill-deploy/SKILL.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Дополнить KRL-054 безопасным чтением расписания, следующего запуска, последнего успеха и
истории, сохранением назначения, получателя age и политики хранения.

Сначала согласовать с владельцем допустимые действия, способ подтверждения и отказы. До
решения не открывать рискованные операции; нерешённый вопрос записать в карточке, не считать
её выполненной.

## Acceptance

- [ ] WHEN выбраны новые endpoint, bucket, region, prefix, публичный получатель, расписание и
      retention THEN подтверждение привязано к изменению назначения и получателя, старый
      секрет не уходит на другой сервер; приватный ключ age не принимается.
- [ ] WHEN запрошена пауза или возобновление THEN явное состояние повторяемо, показано влияние
      на снимок перед обновлением, ручной запуск по UUID остаётся отдельным даже на паузе.
- [ ] WHEN идёт backup/update, изменилась ревизия, получатель неверен или защищённый ввод
      недоступен THEN нет небезопасной подмены; история отличает триггер, размер, время и
      ошибку без ключей, путей и сырой диагностики.
- [ ] WHEN токен не `operator` или его владелец потерял роль admin/owner организации либо
      instance admin THEN отказ до обращения к инфраструктуре, в том числе в открытой
      MCP-сессии; `write` и `provision` недостаточны.
- [ ] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/SKILL.md` отражают права, ограничения и способ проверки.

## Checks

- На временных Postgres и S3 проверить смену endpoint, паузу, историю и невозможность повторно
  использовать старые credentials на другом адресе. Проверить маскирование и отказ без обеих
  ролей.
- На локальном изолированном сервере с тестовой PostgreSQL сравнить REST, MCP и собранный
  krill-cli, включая потерю каждой роли, отключённый API и активный ingress.
- `make test`, `taskmoor validate`.

## Limits / non-goals

Без restore/download, переноса ключей через модель, отключения проверок обновления и запуска
установки. KRL-022 и KRL-061 остаются самостоятельными живыми проверками.
Не использовать права администратора организации вместо `operator`. Не расширять список
разрешений активного ingress. Не возвращать и не журналировать секреты.

## Context

`internal/server/statebackup_handlers.go:72–121` и
`internal/server/statebackup_handlers.go:158–212` — история и формы;
`internal/statebackup/settings.go:66–123` — получатель и сохранение;
`internal/api/statebackups.go:21–77` — нынешние флаги и запуск.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
