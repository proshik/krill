# Sources and releases

Compare `krill_app_config` (`config APP`) with `krill_app_status` (`status APP`).
Report saved settings separately from the running image. Missing or sanitized
build inputs do not authorize replacing them. Never reconstruct a credential.

For a saved source, follow [deploy and verify](../SKILL.md#deploy-and-verify).
Changing a tag is not editing a Git source. If the reply is lost, inspect the
history before deciding what happened. Do not submit another build to find out.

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
