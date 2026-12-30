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
  - internal/server/api_routes_backups.go
  - internal/server/api_state_backup*.go
  - internal/krillcli/cli/statebackup.go
  - internal/krillcli/client/statebackup.go
  - internal/server/statebackup_handlers.go
  - internal/server/statebackup_api.go
  - internal/statebackup/settings.go
  - internal/statebackup/service.go
  - internal/api/statebackups.go
  - docs/guides/krill-backups.md
  - internal/mcpsrv/statebackup.go
  - internal/mcpsrv/state_backup*.go
  - internal/krillcli/cli/commands_backups.go
  - internal/krillcli/cli/state_backup*.go
  - internal/krillcli/client/state_backup*.go
  - internal/server/krillcli_state_backup*_test.go
  - docs/internals/operations.md
  - docs/internals/agent-api/backups.md
  - docs/guides/agent-api/backups.md
  - skills/krill-deploy/references/backups.md
  - internal/statebackup/store.go
  - internal/statebackup/operations.go
  - internal/statebackup/settings_*.go
  - internal/statebackup/service_test.go
  - internal/database/queries/state_backup.sql
  - internal/database/gen/state_backup.sql.go
  - internal/backup/s3*.go
  - internal/selfupdate/updater.go
  - internal/selfupdate/updater_test.go
  - cmd/krill/main.go
  - cmd/krill/statebackup*.go
  - internal/server/statebackup_handlers_test.go
  - internal/server/statebackup_api_test.go
  - internal/krillcli/client/client_drift_test.go
  - docs/internals/agent-api.md
  - internal/web/templates/state_backup.templ
  - internal/web/templates/state_backup_templ.go
  - internal/web/i18n/en.go
  - internal/web/i18n/ru.go
  - test/acceptance/statebackup_test.go
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Дополнить KRL-054 безопасным чтением расписания, следующего запуска, последнего успеха и
истории, сохранением назначения, получателя age и политики хранения.

## Принятый контракт

- Только stock. Все новые операции Agent API доступны старым и новым `operator` без перевыпуска,
  только пока действуют обе роли: `admin`/`owner` организации токена и instance admin. Существующие
  права панели и restricted allowlists не меняются.
- Безопасный обзор и ограниченная история, условная запись политики, явные пауза/возобновление.
  Пауза подтверждает отключение pre-update snapshot; ручной запуск по UUID остаётся отдельным.
  Неизвестный исход не считается ни успехом, ни основанием для автоматического повтора.
- Полная цель и публичный age-получатель сохраняются без браузера после подтверждения конкретных
  нормализованных значений и ревизии. REST и MCP поддерживают безопасный preview; credentials вводит
  оператор только в доверенном TTY `krill-cli` с явным сохранённым HTTPS-контекстом. TLS REST без
  overrides, proxy, redirect, retry и эха; не передавать credentials в модель или MCP. Нет защищённого
  ввода — фиксированный отказ до действий. TTY не является доказательством присутствия человека для сервера.
- При смене цели нужна новая пара S3 credentials; при смене age — отдельный namespace. Приватный
  age-ключ не принимается. Для записи обязательно рабочее шифрование; фактический адрес запросов S3
  проверяется без ослабления netguard. Общий допуск settings/backup/update включает claim, панель и
  scheduler; условная запись через `xmin`, без миграции.

Существующая панель передаёт ревизию формы из GET в POST и требует подтверждения полной
нормализованной цели S3 и публичного age-получателя, привязанного к этой ревизии. Новый экран не
нужен; старые POST без обязательной ревизии или подтверждения не могут обойти проверку. Авторизация
панели не меняется. При реализации адаптировать прямые отправки форм в
`test/acceptance/statebackup_test.go` к этому контракту, не ослабляя сценарии и не запуская стенд.

## Acceptance

- [x] WHEN выбраны новые endpoint, bucket, region, prefix, публичный получатель, расписание и
      retention THEN подтверждение привязано к изменению назначения и получателя, старый
      секрет не уходит на другой сервер; приватный ключ age не принимается.
- [x] WHEN запрошена пауза или возобновление THEN явное состояние повторяемо, показано влияние
      на снимок перед обновлением, ручной запуск по UUID остаётся отдельным даже на паузе.
- [x] WHEN идёт backup/update, изменилась ревизия, получатель неверен или защищённый ввод
      недоступен THEN нет небезопасной подмены; история отличает триггер, размер, время и
      ошибку без ключей, путей и сырой диагностики.
- [x] WHEN токен не `operator` или его владелец потерял роль admin/owner организации либо
      instance admin THEN отказ до обращения к инфраструктуре, в том числе в открытой
      MCP-сессии; `write` и `provision` недостаточны.
- [x] WHEN есть результат или отказ THEN REST, MCP и krill-cli используют одно поведение
      `internal/api`; тесты паритета, матрица, руководства, internals и
      `skills/krill-deploy/references/backups.md` отражают права, ограничения и способ проверки.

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

В матрице — `POST O/krill-backups` (панель).

`internal/server/statebackup_handlers.go:72–121` и
`internal/server/statebackup_handlers.go:158–212` — история и формы;
`internal/statebackup/settings.go:66–123` — получатель и сохранение;
`internal/api/statebackups.go:21–77` — нынешние флаги и запуск.
База `78e56cb`: сверено по исходникам, живой сценарий не проверен.
