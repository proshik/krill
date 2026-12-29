# Link and ingress

Link status, role changes, pairing, peer removal, unpairing, destination and grant
replacement and application egress use the [stock REST/MCP operations](../../internals/agent-api.md#krill-link-krl-004-stage-1),
not CLI commands. Transfer a pairing code only through a protected operator channel,
never in a model conversation. Do not repeat issuance after a lost response.

For an operator on a relay, `krill-cli -c NAME --json link traffic PEER` reads
[traffic counters](../../internals/agent-api.md#link-traffic-krl-055), not delivery
receipts. Compare the same counter set. `link ingress status` is a separate
[admission check](../../internals/agent-api.md#link-ingress-diagnostics-krl-056),
not proof of public DNS or connectivity.

[Actions, access and modes](../../internals/agent-api/link.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
