---
id: KRL-059
title: Менять настройки существующих доменов приложения через API
kind: feature
status: backlog
priority: 2
component: krill
depends_on: []
touches:
  - tasks/KRL-059-app-domain-settings-api.md
  - cmd/krill/main.go
  - cmd/krill/domain_settings_test.go
  - docs/guides/agent-api.md
  - internal/api/service.go
  - internal/server/server.go
  - skills/krill-deploy/SKILL.md
  - internal/api/*domain*.go
  - internal/hostshare/**
  - internal/server/api_handlers.go
  - internal/server/api_*domain*.go
  - internal/server/domain_handlers.go
  - internal/mcpsrv/**
  - internal/krillcli/**
  - docs/internals/agent-api.md
  - docs/internals/networking.md
harness: any
reviews: {spec: 0, code: 2}
created: "2026-12-24"
---

## Goal

Читать и менять TLS, публичность, перенаправление и основной домен
существующего приложения без вкладки Domains.

## Acceptance

- [x] REST, MCP и krill-cli адресуют точный существующий домен и принимают
      желаемые значения, а не команды переключения. Ответ помогает отличить
      сохранённые настройки от подтверждённого состояния маршрута.
- [x] Изменения проходят те же проверки, блокировки общих хостов и обновление
      маршрутов, что UI; повтор не меняет состояние, устаревшее условное
      изменение и конфликт владения ingress отклоняются до записи. Чужой
      ресурс — 404, токен только для чтения не пишет.

## Checks

- На изолированном стенде изменить перенаправление и основной домен, проверить
  фактический redirect с путём и query; проверить TLS/экспозицию, общий хост,
  повторы, гонку конкурирующих изменений и межорганизационный отказ.
- `make test`.

## Limits / non-goals

Без редактирования публичного DNS, удаления доменов и выдачи секретов защиты.
Настройка маршрута через Link — отдельная KRL-057; активные ограничения не обходить.

## Решения исполнителя

Одна настройка за запрос, с обязательной версией чтения. TLS задаётся явно
для всего хоста. Сохранение, результат обновления меток и проверка трафика
разделены. В `touches` добавлены `service.go` и `server.go` для подключения
общего обработчика, `cmd/krill/main.go` для существующей блокировки старта
ingress и инструкция `skills/krill-deploy/SKILL.md` для новых операций.
`cmd/krill/domain_settings_test.go` проверяет реальную блокировку шлюза
до завершения синхронизации; `docs/guides/agent-api.md` описывает операции
и восстановление после сбоя. Повтор с актуальной версией сверяет метки
без перезаписи настроек; имя хоста сопоставляется в сохранённом регистре.

## Context

В сессии Pacer webhook для проверки и смены обычных маршрутов открывали Domains.
UI уже меняет TLS, экспозицию, redirect и primary (`internal/server/server.go:567–572`);
API добавляет домен и читает его состояние, но не предоставляет этих правок
(`internal/server/api_handlers.go:203,219`). Паритет в API ещё не проверен.
