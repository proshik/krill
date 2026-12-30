# App sources and releases

To check what will run, use `GET /api/v1/apps/{ref}/config`, `krill_app_config` or
`krill-cli -c NAME --json config APP`. A repository URL is sanitized; names of build
inputs are not their values. Do not use this response to reconstruct a secret or a
complete build request.

[Remote deploy](../krill-cli.md#deploy-a-saved-source) uses the saved source. A tag
selects an image version, not a Git branch. Follow the accepted deployment ID and
check app status afterwards. A successful submission is not a successful rollout.

## Create or change a source

The operations below are stock-only. Use the [workspace catalog](workspace.md)
for the environment ID and an app ID or exact `project/environment/app` for `APP`.
Existing and new tokens have the same access: read with live membership for the
source read; `operator` with both a live org admin/owner role and instance admin
for the two writes. `write` and `provision` retain their existing powers but
cannot use these writes. Fixed and return-only do not expose the source read
or these writes.

| REST under `/api/v1` | MCP | CLI |
|---|---|---|
| `GET /apps/{ref}/source` | `krill_app_source` (`app`) | `source APP` |
| `POST /environments/{resourceID}/git-apps` | `krill_create_git_app` (body plus `environment_id`) | `create-git-app ENV_ID` |
| `PUT /apps/{ref}/source` | `krill_set_app_source` (body plus `app`) | `set-source APP` |

Review the target, the exact new coordinates, and the next deployment's effects
with the operator before sending `confirm:true`. This field records intent, not
proof of a human approval. Both CLI writes read the REST JSON body from stdin.
Send one object with the exact fields, no nulls or repeated fields.

Create body (all fields required):

```json
{"name":"worker","git_url":"https://git.example.test/team/worker.git","git_branch":"main","dockerfile_path":"docker/Dockerfile","port":8080,"domain":"worker.example.test","confirm":true}
```

This saves an idle application and claims its exclusive internal primary host.
Nothing is cloned, built or deployed. Repeat exactly for the same target to get
`created:false`; changed coordinates or a taken name/host return conflict.

Read `source` before editing. The response contains the saved coordinates and
`revision`, not a live image, Git commit or deployment ID. A legacy field that
cannot be shown safely is omitted with `redacted:true`; do not reconstruct it.
For a Dockerfile app send `source_type:"dockerfile"`, all three Git fields from
the create body, `expected_revision` from the read, and `confirm:true`. For an
image app send:

```json
{"source_type":"image","image":"registry.example.test/team/worker","tag":"v2","expected_revision":"<revision from source>","confirm":true}
```

A Git URL must be HTTPS without credentials, query, fragment or percent escapes.
The Dockerfile path is relative to the checkout; its parent is the build context.
Never encode credentials as any part of a coordinate. No credential bindings or
build inputs are accepted. A real source change is refused with auto-deploy on,
with Git credential/registry bindings or build secrets on a Git app, or when it
changes the repository of a registry-bound image. Same-repository image tag
changes still require the credential host to match. Source type cannot change.

A changed save returns `changed:true`, a new revision and `next_action:"deploy"`.
`changed:false` means this call saved nothing, not that the draft is already live.
On conflict (including stale revision or in-flight deploy), re-read and confirm
before making another change; never refresh the revision and replay automatically.
A foreign target is not found with sufficient access; lack of authority is
forbidden before lookup. Fixed and return-only refuse writes with HTTP 423.

Apply separately with `remote-deploy APP` or `krill_deploy` without a tag override.
Rebuild only requests a no-cache Dockerfile build; use ordinary Deploy for an
image, including a new digest under the same tag. Follow the accepted deployment
ID to convergence. If the write receipt is lost (CLI exit 4), re-read the saved
source or verify the exact create intent instead of automatically resubmitting.

## Auto-deploy

| Operation | Stock REST (under `/api/v1`) | MCP | `krill-cli` |
|---|---|---|---|
| Read status | `GET /apps/{ref}/autodeploy` | `krill_app_autodeploy` (`app`) | `autodeploy APP` |
| Set enabled | `PUT /apps/{ref}/autodeploy` | `krill_set_app_autodeploy` (body plus `app`) | `set-autodeploy APP` (one JSON object on stdin) |
| Install or replace a credential | `PUT /apps/{ref}/autodeploy-secret` (manual protected client only) | not available | `--context NAME set-autodeploy-secret APP` |

Status requires a valid token with live organization membership. It returns `app_id`, `kind`,
`enabled`, `credential_configured` and `revision`; presence does not prove readability or
setup at the recipient. The kinds are `github_push` (Dockerfile) and `ci_deploy_hook` (image).
Writes require `operator` plus live org admin/owner and instance admin; credential writes also
require org owner. Existing tokens keep their levels: `write` and `provision` do not gain these
writes. Insufficient rights are refused before application lookup; a foreign app with sufficient
rights is not found. Neither operation is exposed in fixed or return-only ingress.

For a toggle, confirm the instance, application, mechanism and desired value before submitting:

```json
{"kind":"ci_deploy_hook","enabled":false,"expected_revision":"<revision from status>","confirm":true}
```

A repeated toggle with the current revision and matching state returns `changed:false` and keeps
the revision and credential. A stale revision is refused, including a replay after a changed
write. Turning the hook off does not cancel jobs already accepted. It can be re-enabled with the
same credential; it cannot be enabled without a usable stored credential.

For installation or replacement, leave the hook off, generate 32 random bytes as 64 hex characters
in a password manager, and arrange protected transfer directly to the webhook recipient. Use
**Settings → Auto-deploy** as the organization owner or the dedicated command with an explicit saved
HTTPS context in a trusted, unrecorded foreground terminal. Do not put a value in flags, shell
environment, command arguments, redirected input, transcripts or MCP. The command reads it with
terminal echo off. It submits `kind`, `expected_revision`, `confirm:true`,
`secure_channel_ready:true` and the protected value to the write-only endpoint. The server requires
HTTPS and storage encryption; a flag is not proof of a person or of remote setup. Saving does not
turn the hook on, and Krill does not change any GitHub or CI settings for you. Set the same value
at the recipient outside the agent and enable only after checking setup. Replacing the credential
invalidates the old one.

On a stale revision, review a fresh status before confirming a new request. On CLI exit 4 or
an unconfirmed panel save, read status and keep the hook off if the credential is uncertain.
The panel redirects to Settings to refresh the state. A newer revision is not proof that the
intended value was installed. Do not replay, transmit another credential or enable blindly.
See [webhook delivery rules](../agent-api.md#webhooks) separately.

[Actions, access and modes](../../internals/agent-api/apps.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
