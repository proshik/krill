# Managing Krill without a browser

This is the **executable action matrix**. It tracks the [browser-free goal](../../ROADMAP.md#browser-free-management),
not live acceptance. See [API contracts](agent-api.md) and the [operator skill](../../skills/krill-deploy/SKILL.md).

- Each remote operation gets one row per distinct contract. Read across for its panel entry point,
  REST method and path **under `/api/v1`**, MCP tool and runnable `krill-cli` command (without
  arguments, `=alias`). `—` means absent. A page or form can serve several actions. Panel paths
  use `O` = `/orgs/{orgID}`, `P` = `O/projects/{projID}`, `E` = `P/environments/{envID}`,
  `A` = `E/apps/{appID}`. REST `{ref}` and `backups?app=` require an ID or one exact
  `project/environment/app` in this org. Duplicate paths are `invalid` before effects;
  verify the installation and choose a numeric ID from `apps`. GET of a bare triple is
  status even for `logs` or `deploy`. Escape each REST segment once (`.` → `%2E`,
  `..` → `%2E%2E`, literal `%2F` → `%252F`); an encoded separator is invalid. Encode
  query values normally. Give CLI and MCP literal names. See [references](agent-api.md#application-references-krl-106).
- Modes: **S** stock, **F** installed fixed ingress, **R** return-only. These mark server mounts,
  not successful execution or client installation. With Agent API off, remove REST and MCP in
  every mode, not the panel. `local` commands are not remote operations.
- Access is the minimum bearer level, **not panel RBAC**. Read is org-scoped. Write and provision
  need live org admin/owner. Provision includes write. Operator includes both in its own org and
  designated instance actions, but only while **both** org admin/owner and instance admin.
  Losing either leaves at most org read while membership lasts, even in an open MCP session.
  Foreign targets are 404 after the gate. `can_write` does not imply provision or operator.
- **Gap** names the open task for the missing part, not for the working subset. **Exception**
  explains an intentional difference. **Covered** means matching entry points, not a successful
  rollout, complete diagnostic data or proof of safety. Do not widen permissions from this table.

## Identity and workspace

- [Identity, projects and access](agent-api/workspace.md)

## Applications and releases

- [Applications and releases](agent-api/apps.md)
- [Provisioning](agent-api/provision.md)

## Routing and data

- [App domains](agent-api/domains.md)
- [Database instances, logical databases and buckets](agent-api/data.md)
- [Tenant backups and instance state](agent-api/backups.md)

## Operators and telemetry

- [Instance operations](agent-api/operations.md)
- [Status, monitoring and telemetry](agent-api/monitoring.md)

## Link and alternate runtimes

- [Link and alternate runtimes](agent-api/link.md)

## Local and machine-only surfaces

- [Local and machine-only surfaces](agent-api/local.md)

## Updating the contract

1. Edit the linked fragment in the same change as the action. Use a unique action title
   (including distinct titles for stock and fixed Deploy); no action rows in this index.
   Keep the eight columns, backtick each path/tool/command, separate entries with comma-space
   and use `—` for absence.
   Add a `checkResponseTypes` pair in the client family’s own `*_test.go` for
   copied JSON. Link traffic and ingress pass through raw JSON; test those on the wire instead.
2. For missing coverage use `Gap [KRL-NNN] (area): reason` and a reference in the same fragment to the exact
   open card. `area` names the planned CLI file family in that card's `touches` (for example,
   `link` for `internal/krillcli/cli/link*.go`, not `provision`). For each panel-only gap,
   cite a distinctive panel method and path from the row in backticks in the card's Context.
   This distinguishes owners even when two cards edit the same topic. The check requires the
   CLI family and the exact repository path of that fragment, resolves the Markdown link and
   task ID, requires `status: backlog` with
   outstanding Acceptance and rejects `Task:` trailers in available first-parent history
   (history can be shallow or absent in archives). Close gaps by updating the row, never
   by accepting a new count. Review `Exception:`
   rows separately with the access owner before changing a boundary, especially F and R.
   Include the effect, denial and role tests and update both guides and the operator skill.
3. Give each Markdown file in `agent-api/` its own single-line bullet link above.
   Both readers reject missing, empty, repeated or unlinked fragments.
   An operation within an existing topic needs no index edit.
   Run `make test`. `TestAgentSurface` walks actual chi mounts, probes each mounted method
   for each known app suffix and reads `tools/list` at `/mcp` and a path under `/mcp/*`.
   `TestCommandCoverage` walks Cobra, including runnable parents and aliases.
   These check inventory, not every argument or effect. A new branch behind an unchanged
   wildcard outside the app verb dictionary, a new form field, query switch or flag requires
   an explicit case. No registrations or grants are generated from this document.

## Evidence and completion

Local PostgreSQL and HTTP fixtures are not a live installation. [KRL-105] owns disposable
end-to-end acceptance, [KRL-061] the two-installation round trip, [KRL-014] CI, diagnostics and
provisioning, [KRL-015] real registry delivery and [KRL-012] database migration.

[KRL-012]: ../../tasks/KRL-012-live-db-volume-move.md
[KRL-014]: ../../tasks/KRL-014-live-agent-api-ci-diagnostics.md
[KRL-015]: ../../tasks/KRL-015-live-krill-cli-local-build.md
[KRL-061]: ../../tasks/KRL-061-api-only-operator-acceptance.md
[KRL-105]: ../../tasks/KRL-105-browser-free-acceptance.md
