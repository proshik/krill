# Status and monitoring

Read `krill_app_status` or `krill-cli -c CONTEXT --json status APP`. Separate
desired replicas, actual task states, health and available samples. Never turn
missing CPU or memory into zero. Check the deployment ID and time before attributing
a failure to the current release.

For historical cluster usage ask the instance operator to check Monitoring. Do not
use an organization token to infer another tenant's workload or treat a running
task as proof of successful metrics collection.

[Context, approval and secret handling](../SKILL.md#four-rules)
