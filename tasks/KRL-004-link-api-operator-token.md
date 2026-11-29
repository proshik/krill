---
id: KRL-004
title: Operator token level and agent API operations for the Krill link (stage 1)
kind: feature
status: backlog
priority: 2
component: krill
depends_on: [KRL-002]
touches:
  - docs/guides/agent-api.md
  - docs/internals/agent-api.md
  - docs/internals/networking.md
  - docs/internals/security.md
  - go.mod
  - internal/api/errors.go
  - internal/api/identity.go
  - internal/api/identity_integration_test.go
  - internal/api/identity_test.go
  - internal/api/link.go
  - internal/api/link_operator.go
  - internal/api/service.go
  - internal/database/gen/link.sql.go
  - internal/database/gen/link_egress.sql.go
  - internal/database/gen/querier.go
  - internal/database/migrations/000068_api_token_operator.down.sql
  - internal/database/migrations/000068_api_token_operator.up.sql
  - internal/database/queries/link.sql
  - internal/database/queries/link_egress.sql
  - internal/link/client.go
  - internal/link/egress_integration_test.go
  - internal/link/link_integration_test.go
  - internal/link/relay.go
  - internal/link/relay_egress.go
  - internal/link/service.go
  - internal/link/service_egress.go
  - internal/link/store.go
  - internal/link/store_egress.go
  - internal/link/store_egress_test.go
  - internal/mcpsrv/link.go
  - internal/mcpsrv/server_test.go
  - internal/mcpsrv/tools.go
  - internal/server/api_handlers.go
  - internal/server/api_link.go
  - internal/server/api_link_pair_test.go
  - internal/server/api_link_test.go
  - internal/server/api_middleware.go
  - internal/server/api_middleware_test.go
  - internal/server/api_token_handlers.go
  - internal/server/api_token_handlers_test.go
  - internal/server/link_handlers.go
  - internal/server/link_handlers_test.go
  - internal/server/server.go
  - internal/web/i18n/en.go
  - internal/web/i18n/ru.go
  - internal/web/templates/api_tokens.templ
  - internal/web/templates/api_tokens_templ.go
  - skills/krill-deploy/SKILL.md
harness: any
reviews: {spec: 0, code: 2}
created: "2026-11-27"
---

## Goal

Expose core Link and egress configuration through `/api/v1` and `/mcp`.
Link is instance-level infrastructure, while agent API tokens are scoped to one
organization. Add one step to the existing token ladder instead of a second
kind of token, so an operator token can also be used for everyday deploys.

## Acceptance

- [x] WHEN the migration runs THEN `api_tokens_level_check` is recreated wider with
      `'operator'` (the 000063 pattern); the previous release, which compares levels
      with `write`/`provision` only, treats an `operator` token as read-only — a
      unit test pins that an unknown level gains nothing.
- [x] WHEN a token has level `operator` THEN it can do everything `provision` can in
      its organization, plus the link operations below, as long as its owner is
      live org admin AND live `users.is_admin` (re-read on every request, like the
      role today; `Identity` gains the flag). Only an instance operator can mint it:
      the level is not offered to others and the server answers 400. The token page
      says in one line that the link operations it allows are instance-wide.
- [x] WHEN called with a live `operator` token THEN these operations have the same
      contract over REST and MCP (REST paths below are relative to `/api/v1`):
      `krill_link_status` / `GET /link`;
      `krill_link_set_role` / `PUT /link/role {role, link_host?}`;
      `krill_link_pairing_code` / `POST /link/pairing-codes {peer_name}` →
      `{code, expires_at}` (relay; deliberately non-idempotent, no automatic retry);
      `krill_link_pair` / `POST /link/pair {code}` (client; HTTP 409 / MCP tool
      error `already_paired` if a pair is saved, without replacing it or redeeming
      the submitted code);
      `krill_link_remove_peer` / `POST /link/peers/{name}/remove` (relay);
      `krill_link_unpair` / `POST /link/unpair` (client);
      `krill_link_set_destinations` / `PUT /link/destinations {destinations}`
      (relay; full array of `host:port` strings);
      `krill_link_set_org_grants` / `PUT /link/org-grants {orgs}`
      (client; full array of numeric organization IDs). Repeated role, remove-peer
      and unpair requests are no-ops in the already-desired state. Repeating
      a relay role still checks prerequisites and hostname reservation.
- [x] WHEN an instance list is replaced THEN `[]` clears it, the entire canonical
      set commits atomically, and any invalid element rejects the whole change.
      Replacements serialize with UI edits. Only committed changes notify the
      relay or client; repeat sets do not. An uncertain relay COMMIT fails the
      call and schedules a read to deliver a confirmed change, never retries
      the write. The relay cap of 50 applies after deduplication, and grant IDs
      retain full integer precision. The rollback gate applies to grant
      additions, not pure revocations.
- [x] WHEN called with a `read`/`write` token of a granted organization THEN
      `krill_app_link` / `GET /apps/{app}/link` (read) and `krill_app_set_egress` /
      `PUT /apps/{app}/egress {destinations}` → `{pending}` (write) work; the
      save can affect routes before redeploy for an already-attached app, so
      confirm production before saving. `pending` compares the saved list with
      the last successful deploy that recorded Link; a separately authorized
      `krill_deploy` updates attachments. Grant checks serialize with the
      save; outside a granted organization and cross-org are both 404. App verbs are one segment (the router
      peels one, `internal/server/api_handlers.go:127-145`) and `link` and `egress` go
      into `refShapedVerbs`, so `GET /api/v1/apps/project/prod/link` — today the status
      of an app named `link` — keeps working (a test pins it).
- [x] WHEN status is returned THEN it carries fingerprints and expiry dates, never
      keys or whole certificates, and errors by category without resolver
      addresses; the pairing code is returned only by issuance
      (`krill_link_pairing_code` / `POST /link/pairing-codes`). The role is in
      `krill_link_status`, which uses `link_host_conflict` for a route collision;
      `krill_whoami` is unchanged. Invalid MCP pairing input is reported without
      reflecting input or validator detail.
- [x] WHEN docs are updated THEN `docs/internals/agent-api.md` lists the level and
      the operations and records that remove-peer, unpair and narrowing a list are
      the first operations of the agent API that remove configuration (operator
      level only); `docs/internals/security.md` gets the level;
      `docs/internals/networking.md` records pairing and list invariants;
      `skills/krill-deploy/SKILL.md` gets a Link runbook and
      `docs/guides/agent-api.md` explains operator scope and links to both.

## Checks

- Unit: token-level gates, including unknown levels; MCP tool schemas stay flat
  (`TestProvisionToolSchemasAreFlat`).
- Integration: the level × role × `is_admin` matrix for all ten REST and MCP calls,
  including demotion on the next request within an open MCP session. Exercise
  pairing and egress against local Link endpoints and PostgreSQL.
- `make generate` and a repeat generation with no drift, `make test` with
  Colima, `make lint-migrations`, the local tagged Link integration tests,
  `taskmoor validate`, and whitespace checks including new files.

## Limits / non-goals

- Stage 2 operations (ingress) are part of KRL-005.
- No `krill-cli` commands for the link here.

## Context

- `internal/api/identity.go:25-56` (levels, `CanWrite`, `CanProvision`),
  `internal/database/migrations/000063_api_token_provision.up.sql`,
  `internal/server/api_token_handlers.go`.
- Whatever an agent reads over MCP reaches its model provider: the pairing code is
  single-use, expires in 10 minutes and is useless once redeemed.

## Implementation notes

- `Store.issueCode` takes `expires_at` from the inserted PostgreSQL row.
  The relay stores only the secret's hash; issuance never recovers a previous
  code. The existing UI code-creation path still uses the same store operation.
- `Service.PairIfUnpaired` checks the saved pair and performs redemption under
  `opMu`. The refusal does not assert anything about the submitted code. The
  UI continues to allow explicit re-pairing through its existing path.
  The stored role and pairing are checked again under the settings row lock
  before saving. Cancellation closes the temporary session without waiting for
  the reply deadline; bounded retry under a live context keeps the same key.
- `Store.editLinkLists` serializes replacements and incremental UI edits on
  `LockLinkSettings`, even for empty lists. `LockLinkGrantOrganizations` holds
  requested organization IDs through the transaction. A replacement applies
  its set difference in that transaction. Relay delivery checks the confirmed
  list against the last successfully sent list. An app save checks the persisted
  role, grant and app ownership under `AppRouting` and the settings/app locks.

### Verification and status

- `TestOperatorMigrationPreservesPreviousLevels` creates the old levels under
  the 000067 CHECK, authenticates them after up, and checks new `operator`
  rows and downgrade to `read`. The previous binary was not run.
- The REST/MCP permission matrix and demotion tests cover all ten operations
  and live rights in an existing MCP session. Relay reapplication tests cover
  the healthy no-op, refused host reservation and safe status category.
- The local pairing test confirms that a refused second peer's code remains
  redeemable after explicit unpair. A tagged test checks cancellation while
  reading a pairing reply, release of the operation lock and same-key retry.
- PostgreSQL tests cover canonical destination limits, exact MCP integer IDs,
  persisted role and grant checks, and nonempty app selections with pending
  transitions. A tagged test supplies a controlled COMMIT result and checks the
  existing relay session receives a confirmed change, not a rollback or no-op.
- Uncached `make test` with Colima, both `make generate` runs (no drift),
  migration lint, `taskmoor validate`, and the whitespace check including new
  files passed. Tagged Link integration passed locally (19 tests); the live
  Swarm egress test was intentionally excluded.
- The claim stays in progress. Local verification does not establish review,
  merge, release or live Swarm acceptance.
