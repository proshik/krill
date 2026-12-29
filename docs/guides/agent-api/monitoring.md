# Monitoring and telemetry

For a single application, use `GET /api/v1/apps/{ref}`, `krill_app_status` or
`krill-cli -c NAME --json status APP`. Compare desired and running replicas, recent
tasks and individual health checks. Missing CPU or memory is not zero. A recent
failure can belong to an older task.

For historical cluster data use the operator Monitoring page. A task sample is not
a cluster time series or evidence that an external collector can scrape the service.
Keep [application metrics](../metrics.md) separate from [node collection](../observability.md).

[Actions, access and modes](../../internals/agent-api/monitoring.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
