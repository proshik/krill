# Sources and releases

Compare `krill_app_config` (`config APP`) with `krill_app_status` (`status APP`).
Report saved settings separately from the running image. Missing or sanitized
build inputs do not authorize replacing them. Never reconstruct a credential.

For a saved source, follow [deploy and verify](../SKILL.md#deploy-and-verify).
Changing a tag is not editing a Git source. If the reply is lost, inspect the
history before deciding what happened. Do not submit another build to find out.

## Auto-deploy

Use `krill_app_autodeploy` / `krill-cli autodeploy APP` in stock Krill. A read token
with live organization membership is enough. The result contains `app_id`, `kind`,
`enabled`, `credential_configured` and `revision`; it is not proof of webhook delivery.

For `krill_set_app_autodeploy` / `krill-cli set-autodeploy APP`, get approval for the
exact instance, application, `kind` and desired `enabled` value first. Include the
fresh `expected_revision` and `confirm:true` (plus `app` for MCP). Only an operator
token with live organization admin/owner and instance admin can write. Existing
write/provision tokens cannot. A conflict requires a fresh read and confirmation,
not an automatic retry. Disabling does not cancel queued jobs.

Do not ask the user to provide a credential in chat, command arguments or tool
input. For first setup or replacement, direct an organization owner to the
protected panel on HTTPS or, with an operator token, to run
`krill-cli --context NAME set-autodeploy-secret APP` personally in a trusted,
unrecorded terminal. Do not run that command on their behalf. The hook must be
off, storage encryption must be on, and transfer to the intended recipient must
be prepared outside the agent. Krill does not publish to GitHub or CI. On an
uncertain outcome (including exit 4), re-read, do not resubmit, and leave the hook
off until the owner verifies setup. Never send the public hook as a credential
probe: a valid request may deploy.

## Create a Git app or change a saved source


Use stock Krill. `krill_app_source` (`source APP`) needs a read token with live
membership. `krill_create_git_app` (`create-git-app ENV_ID`) and
`krill_set_app_source` (`set-source APP`) need an operator token whose owner is
still an admin/owner of this organization and an instance admin. Older tokens of
that level work; `write` and `provision` cannot use these source writes.

1. Identify the instance and org and read the target (`source APP` for a change,
   workspace for the create environment ID). Show the operator the target ID,
   old and proposed safe coordinates, and what the next Deploy can run. Get
   explicit agreement to this operation before sending `confirm:true`. The
   confirmation is not a server-side approval workflow.
2. To create, pass `name`, `git_url` (HTTPS, no userinfo/query/fragment/escapes),
   `git_branch`, `dockerfile_path` (relative), `port`, `domain`, `confirm:true`.
   The tool adds `environment_id`; CLI sends the rest as JSON on stdin. Check
   `created` and ID. The primary is internal and exclusive; no deploy is queued.
3. To edit, send `source_type`, the complete Git triple or `image` plus `tag`,
   `expected_revision` from the source read and `confirm:true`. The tool adds
   `app`; CLI reads the other fields from stdin. Never send credentials, change
   source type or reconstruct a redacted coordinate. Auto-deploy, Git credentials
   or build secrets, private registry repository changes and in-flight deployments
   can block the edit. Do not disable protections or detach credentials on retry.
4. Check the receipt and re-read the saved source. `next_action:deploy` means
   saved, not live. If the reply was lost or revision stale, compare the saved
   values and stop for a fresh decision; do not auto-retry with a refreshed
   revision. Exact create repeats return the existing matching app only.
5. When authorized to roll out, use ordinary Deploy without an override and
   verify the returned deployment ID. Use Rebuild only for a Dockerfile build
   without cache; for an image, ordinary Deploy is the re-pull path.

[Context, approval and secret handling](../SKILL.md#four-rules)
