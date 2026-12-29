# App sources and releases

To check what will run, use `GET /api/v1/apps/{ref}/config`, `krill_app_config` or
`krill-cli -c NAME --json config APP`. A repository URL is sanitized; names of build
inputs are not their values. Do not use this response to reconstruct a secret or a
complete build request.

[Remote deploy](../krill-cli.md#deploy-a-saved-source) uses the saved source. A tag
selects an image version, not a Git branch. Follow the accepted deployment ID and
check app status afterwards. A successful submission is not a successful rollout.

[Actions, access and modes](../../internals/agent-api/apps.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
