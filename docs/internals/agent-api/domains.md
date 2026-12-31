# App domains

[Matrix key and mode definitions](../agent-api-coverage.md) · [REST, MCP and CLI guide](../../guides/agent-api/domains.md)

`DomainSettings` uses the current host revision. Saving a change and synchronizing labels are separate outcomes. Host-wide TLS can affect other apps. Domain creation belongs to provisioning.

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Inspect DNS and gateway TLS | — | `GET /apps/{ref}/domain-status` | `krill_domain_status` | `domains` | read | S | Exception: agent diagnostic, not proof of public routing or delivery. |
| Read host revision | `GET A/` | `GET /apps/{ref}/domain-settings` | `krill_domain_settings` | `domain-settings` | read | S | Covered: pass host query; protection kinds only. |
| Change TLS, exposure, redirect or primary | `POST A/domains/{domainID}/tls`, `POST A/domains/{domainID}/exposure`, `POST A/domains/{domainID}/redirect`, `POST A/domains/{domainID}/primary` | `PUT /apps/{ref}/domain-settings` | `krill_set_domain` | `set-domain` | write | S | Covered: host-wide TLS; check label_sync and verify route separately. |
| Read a domain assignment and revision | `GET A/` | `GET /apps/{ref}/domain-paths` | `krill_domain_paths` | `domain-paths` | read | S | Covered: exact host query; live membership; no route probe. |
| Replace the complete path set | `POST A/domains/{domainID}/paths` | `PUT /apps/{ref}/domain-paths` | `krill_set_domain_paths` | `set-domain-paths` | operator | S | Covered: exact assignment id and revision; explicit confirmation for all paths; both live admin privileges. |
| Detach a secondary assignment | `POST A/domains/{domainID}/delete` | `POST /apps/{ref}/domain-detach` | `krill_detach_domain` | `detach-domain` | operator | S | Covered: exact confirmation and revision; both live admin privileges; check traffic before reassignment. |
| Basic auth and IP allowlist | `POST A/domains/{domainID}/basic-auth`, `POST A/domains/{domainID}/basic-auth/delete`, `POST A/domains/{domainID}/allowed-ips` | — | — | — | — | S | Gap [KRL-075] (domain_protection): no protection editing. |

[KRL-075]: ../../../tasks/KRL-075-app-domain-protection-api.md

KRL-074 uses `internal/api` and hostshare for both cookie and bearer writes. A recognized
bearer level and current membership permit reads; the new writes require a live org admin or
owner and instance admin with an `operator` token, including tokens already issued. Stock
cookie forms retain org-admin access independently of the Agent API. Existing KRL-059 rights
and payloads are unchanged; no additions to fixed or return-only ingress. An acknowledged
save or removal is not proof of applied traffic. The separate `label_sync` result and
`route: unverified` require checking the actual backend before reusing any released route.
