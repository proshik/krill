# Deployments

## Deploy, reload or stop

On the Deployments tab, **Deploy** queues work. Check its result in the history.
A refused deploy does not replace the saved Git source, image or tag. When the
panel submits an inline source edit, it travels with the accepted job. From the
[Agent API](agent-api/apps.md#create-or-change-a-source), save source coordinates
first, then use ordinary **Deploy** to apply that draft. **Rebuild** builds a
Dockerfile without cache. For an image, use Deploy to resolve the saved tag and
roll out again; the legacy panel image Rebuild POST runs the same image path.

**Reload** restarts the current spec without applying saved settings when the
service exists and wants tasks. Otherwise it queues a full deploy with saved
settings, even for a global service with no eligible nodes. If Krill cannot
read the service, it does neither.

**Stop** cancels queued and preparing deployments, then scales to zero or removes
a global service. It does not revert a tag accepted with a deployment. An error
can mean the stop request went through but Krill could not save the deployment
outcome or app status. Check the live state and history before starting again.

## Settings that are not deployed yet

Variables, database and bucket links, the metrics token, resources, the command,
the healthcheck, volumes, published ports and placement take effect at the next
deploy. Once you save one of them while the app runs, the app's header shows
**changes not applied**, the tab that holds the setting and the app's card on the
environment canvas get a dot, and the current deployment on the **Deployments**
tab names what changed after it. Domains apply at once and are not marked.

The **Variables** and **Settings → Resources** forms save a whole section.
If another tab or an API client saved a change, Krill refuses the older form.
Even a status update can invalidate it. Refresh the page, review the saved
settings and re-enter only the changes you still want. Krill does not merge,
retry or deploy them. Remove duplicate names and literals already supplied by
links or the metrics token, including empty placeholders in a clone.
After upgrading, close old panel tabs to discard any Settings pages still
cached by the previous version.

**Apply settings** deploys the saved settings on
the image the app runs now: it does not pull the image's tag again or rebuild the
source, and runs the pre-deploy command as a deploy would. It is offered when the
image or build settings themselves did not change and the running image is
pinned by digest (registry images whose digest Krill resolved, and Dockerfile
builds when `KRILL_SECRET_KEY` is set or a pre-deploy command exists). A node
that lacks a registry image pulls it by digest, which needs the registry. A
Dockerfile build exists only where it was built: Apply settings is refused
unless every node the app may run on has it, so pin such an app to that node.
Otherwise **deploy again** is the highlighted action. A stopped app shows
nothing: starting it deploys the current settings. Apps deployed before Krill
recorded what a deploy applies show nothing until their next deploy.

## Run a command before deployment

Organization admins can set the app's **Settings** tab → **Resources** → **pre-deploy command**,
for example `./migrate up`. Leave it empty to disable it. Save the form, then deploy.

Krill runs the command once in a disposable container using the **new image**,
the application's resolved environment and its current organization network.
The image must contain `/bin/sh`; Krill overrides its entrypoint with
`/bin/sh -c`, preserving its user and working directory. The container receives
the application's effective CPU/memory limits, no application volumes and no
published ports. Image healthchecks and automatic restarts are disabled.

The old application stays running throughout this step. Exit status zero allows
Krill to prepare volumes and start the rolling update. A nonzero exit, timeout,
or cleanup failure fails the deployment before changing the application service.
The command has a five-minute limit, also bounded by the deployment's overall
ten-minute deadline. Shutdown cancels it and attempts to remove the container.
If a worker becomes unreachable, removal cannot be guaranteed; cleanup errors
are logged and startup tries to remove interrupted pre-deploy containers.
Commands are never automatically resumed.

For pinned/global placement, Krill chooses one ready, active selected node
(stable node-ID ordering), even if the application has several replicas. For
unrestricted placement it prefers an active manager, then another ready node.
A locally built image must exist on the selected node; Krill does not distribute
local images to workers. Registry images are pinned by digest before the command
runs; inability to resolve the digest fails this deployment instead of falling
back to a mutable tag. The service uses the same immutable image reference.

Deploy, Rebuild, Apply settings, deploy webhooks and API-triggered deployments share this step.
Reload of a running service does not deploy a new image and does not run it.
The internal organization-network migration skips it.

Database changes are **not undone** when the command or subsequent rolling
update fails. Write migrations compatible with the still-running old application
and safe to run again on a later deployment. Rollback of application code cannot
undo database migrations.

Command output appears in deployment logs. Krill masks literal application env
values, including values split across output chunks, before storing or streaming
the output. This cannot recognize values transformed or encoded by your command.
Do not print secrets or put them in the command text; use environment variables.

## Auto-deploy

In **Settings → Auto-deploy**, Dockerfile apps use a signed GitHub push; image apps
use a CI deploy hook. Both are off by default. The panel shows the hook URL but
never its credential. The organization owner prepares the credential and enters
it through an HTTPS form or the protected [manual CLI command](agent-api/apps.md#auto-deploy)
while the hook is off. Transfer the same credential to the recipient separately,
then enable the hook. A CI request must use `Authorization: Bearer`, not a bare
Authorization value, a command-line secret, or a token in the URL. Disabling
keeps the credential and does not stop deployments already admitted.

## Roll back an application release

In **Deployments**, organization admins can choose **Rollback** on a confirmed
release. The confirmation explains that this restores both the running release
and its runtime editor settings. Rollback is a fresh deployment, with a reference
to the original history entry. The same per-app and per-organization queue limits
apply. It skips building and the pre-deploy command, then waits for the new tasks
to become healthy and for Swarm's update to settle.

The snapshot restores the immutable image, source image/tag or Git coordinates,
raw environment text and its public/secret classification, container command,
internal HTTP port, replicas, effective CPU/memory limits, restart policy,
healthcheck and pre-deploy command. Runtime editors are updated only after a
successful rollout. A later normal **Deploy** reads these restored settings and
runs the restored pre-deploy command; it resolves the configured image tag or
Git branch again, so a mutable tag or branch may have advanced since the snapshot.
The snapshot keeps raw resource fields separately from effective limits. Rollback
uses the historical effective limits; a later normal Deploy applies current
instance defaults wherever the restored editor fields inherit them.

Network, domains, TLS, access protection and observability identity stay current.
Volumes, published ports and placement must still match the release; their
underlying volumes, images and selected nodes must remain available. Krill does
not recreate missing volumes or move the release to another node to make a
rollback succeed. Before starting the old image, rollback applies the configured
volume ownership, just like an ordinary deploy; it does not restore volume data.
Database-link identity and injected credentials, and metrics
configuration/token, must match the snapshot. Changes cause a refusal instead of
silently substituting a different credential. Literal connection strings in env
are restored as literals; Krill cannot verify external database state.

Database/volume contents, registry/Git credentials and build settings are not
restored. Git URL user-info is omitted from source provenance. Current registry
credentials must be usable for the old image's registry. A locally built image
must be present on every eligible placement node; registry images can be pulled
by their stored digest. Old deployment tags are retained, but no image retention
or distribution service is added: registry deletion or manual image pruning can
make a release unavailable. Krill never rebuilds or falls back to the current
contents of an old mutable tag during rollback.

Snapshots require **KRILL_SECRET_KEY** and are encrypted with record-bound AEAD.
Without a key, ordinary deployments still work, but no rollback snapshot is
created. Missing/wrong keys, damaged snapshots and unsupported snapshot versions
fail closed. Old history entries without a snapshot, failed deployments and
updates that never reached confirmed convergence have no rollback action.

Do not edit runtime settings while rollback is queued or rolling out. Krill checks
for changes before the service update and conditionally restores editor settings
after convergence. A concurrent edit is preserved and the rollback is recorded as
failed. If that edit arrived during rollout, the service may already be running
the selected older image while editors retain the concurrent edit; inspect the
history before deploying again. External topology changes can likewise race a
Docker operation, so dependency checks cannot provide a transaction over Docker,
PostgreSQL and external databases.
