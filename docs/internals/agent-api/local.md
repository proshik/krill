# Local and machine-only surfaces

[Matrix key and mode definitions](../agent-api-coverage.md)

Cobra-generated help and completion, local build, registry push and dry-run are not remote
actions. Direct upload is refused ([KRL-025]). `krill ingress` is the host binary, not
`krill-cli`; systemd, gateway-client rotation, DNS and off-host recovery remain separate.

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Save token | — | — | — | `login` | — | local | Exception: stores an existing token after whoami validation, not a password exchange. |
| Manage contexts | — | — | — | `context`, `context use`, `context rm=logout` | — | local | Exception: local storage, not server revocation. |
| Initialize | — | — | — | `init` | — | local | Exception: writes a project file after app discovery, not app creation. |
| Client version | — | — | — | `version` | — | local | Exception: local binary, not the server release. |
| Static assets | `* /static/*` | — | — | — | — | SF | Exception: browser resources, not application actions. |
| External hook delivery | `POST /webhooks/github/{appID}`, `POST /webhooks/deploy/{appID}` | — | — | — | — | S | Exception: separately authenticated events, not bearer commands. |
| Gateway and egress configuration | `GET /_krill/gateway/config`, `GET /_krill/link/egress-config` | — | — | — | — | SF | Exception: private provider protocols, not read APIs. |
| Alloy configuration | `GET /_krill/alloy/apps` | — | — | — | — | S | Exception: private collector protocol. |
| Installed gateway snapshot | `GET /_krill/gateway/ingress` | — | — | — | — | F | Exception: private provider protocol. |

[KRL-025]: ../../../tasks/KRL-025-cli-direct-image-upload.md
