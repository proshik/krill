# App domains

[Matrix key and mode definitions](../agent-api-coverage.md) · [REST, MCP and CLI guide](../../guides/agent-api/domains.md)

`DomainSettings` uses the current host revision. Saving a change and synchronizing labels are separate outcomes. Host-wide TLS can affect other apps. Domain creation belongs to provisioning.

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Inspect DNS and gateway TLS | — | `GET /apps/{ref}/domain-status` | `krill_domain_status` | `domains` | read | S | Exception: agent diagnostic, not proof of public routing or delivery. |
| Read host revision | `GET A/` | `GET /apps/{ref}/domain-settings` | `krill_domain_settings` | `domain-settings` | read | S | Covered: pass host query; protection kinds only. |
| Change TLS, exposure, redirect or primary | `POST A/domains/{domainID}/tls`, `POST A/domains/{domainID}/exposure`, `POST A/domains/{domainID}/redirect`, `POST A/domains/{domainID}/primary` | `PUT /apps/{ref}/domain-settings` | `krill_set_domain` | `set-domain` | write | S | Covered: host-wide TLS; check label_sync and verify route separately. |
| Replace paths or remove secondary domain | `POST A/domains/{domainID}/exposure`, `POST A/domains/{domainID}/delete` | — | — | — | — | S | Gap [KRL-074] (domain_paths): existing paths read-only to agents. |
| Basic auth and IP allowlist | `POST A/domains/{domainID}/basic-auth`, `POST A/domains/{domainID}/basic-auth/delete`, `POST A/domains/{domainID}/allowed-ips` | — | — | — | — | S | Gap [KRL-075] (domain_protection): no protection editing. |

[KRL-074]: ../../../tasks/KRL-074-app-domain-paths-api.md
[KRL-075]: ../../../tasks/KRL-075-app-domain-protection-api.md
