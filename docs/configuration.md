# Configuration

Krill reads its configuration from `KRILL_*` environment variables. The installer writes
them to `/etc/krill/krill.env`; after editing that file, run `systemctl restart krill`. For
local development, see [`.env.example`](../.env.example).

Durations use Go syntax (`30s`, `15m`, `48h`); sizes use human units (`256m`, `1g`, `5gb`).

## Required

| Variable | Purpose |
|----------|---------|
| `KRILL_DATABASE_URL` | PostgreSQL connection string for Krill's own state. |
| `KRILL_ADMIN_EMAIL` | Email of the instance administrator, created on startup if missing. |
| `KRILL_ADMIN_PASSWORD` | That administrator's initial password. |

## Server and URLs

| Variable | Default | Purpose |
|----------|---------|---------|
| `KRILL_LISTEN_ADDR` | `:8080` | HTTP bind address of the Krill UI and API. |
| `KRILL_HOST` | `localhost` | Public hostname used in external database connection strings. |
| `KRILL_PUBLIC_URL` | derived | Externally reachable base URL, shown in webhook URLs. Defaults to `https://<panel domain>` once one is confirmed, otherwise to `scheme://KRILL_HOST`, with the scheme taken from `KRILL_COOKIE_SECURE`. |
| `KRILL_BASE_DOMAIN` | `127-0-0-1.sslip.io` | Suffix of each app's auto-generated domain. |
| `KRILL_DOCKER_HOST` | — | Docker daemon address, e.g. a Colima socket. Empty uses the Docker default. |
| `KRILL_NETWORK` | `krill-net` | Traefik's default provider network, and the fallback for an organization not yet moved onto its own `krill-org-<id>` network. |
| `KRILL_OVERLAY_MTU` | `0` | MTU containers see on the overlay networks Krill creates; `0` keeps Docker's 1450, which assumes a 1500-byte swarm interface. Over a WireGuard tunnel (MTU 1420) set it to 1370, the interface MTU minus 50 bytes of VXLAN, or large responses stall. Applies only when a network is created; see [Overlay MTU](architecture.md#overlay-mtu) for existing ones. The installer writes it on a fresh install whose swarm interface is smaller than 1500 bytes. |
| `KRILL_ADVERTISE_ADDR` | — | The manager's Swarm address, an IP or a hostname. Workers join the cluster at it, the cluster firewall keeps it allowed, and the gateway reaches the Krill UI at it when the UI has a [domain](guides/domains.md#serve-the-krill-ui-on-a-domain). Adding a worker, locking down the firewall and the panel domain all need it. The installer detects and writes it. |
| `KRILL_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. |
| `KRILL_LOG_FORMAT` | `text` | `text` or `json`. |

## Gateway

| Variable | Default | Purpose |
|----------|---------|---------|
| `KRILL_LINK_LISTEN_ADDR` | `:8445` | Bind address of the [Krill link](guides/link.md)'s gateway listener, open while the link role is not `off`. Only this installation's gateway connects to it: every connection must start with a PROXY v2 header and then TLS with the gateway's client certificate, or it is closed. A relay's gateway reaches it at `KRILL_ADVERTISE_ADDR` and this port, so it must not bind to loopback. Under a firewall lockdown the port is open to the gateway only (re-apply the lockdown after turning the link on). |
| `KRILL_LINK_INGRESS_PREPARE_HOST` | — | Opts the installed Linux systemd client into preparing one canonical HTTPS app hostname. Requires pairing, an org grant, a migrated org network, one local Swarm manager and `KRILL_SECRET_KEY`. A manual panel Deploy signs the app's actual task; setting the option does not deploy an app, switch the gateway, or admit Link traffic. See [fixed application ingress](internals/networking.md#installed-fixed-application-ingress). |
| `KRILL_LINK_INGRESS_HELPER_IMAGE` | — | Exact preloaded native Linux image ID (`sha256:…`) for the fixed app's ingress helper. It must contain the installed Krill binary at `/usr/local/bin/krill`, executable and reachable by the unprivileged helper, with no inherited environment or image volumes. Verified at explicit `krill ingress start`, not used for preparation. |
| `KRILL_LINK_INGRESS_ACME_LETS_ENCRYPT` | `false` | Opts `krill ingress start` into production Let's Encrypt TLS-ALPN-01 for the fixed app. Requires `KRILL_LINK_INGRESS_PREPARE_HOST` and public DNS pointing the app hostname to the relay on `:443`. Uses the stock ACME contact (`KRILL_ACME_EMAIL`, otherwise the admin email), system TLS roots and its own `le-alpn` account and certificate store (`/letsencrypt/acme-alpn-public.json`). Cannot be combined with private ACME settings or `KRILL_ACME_STAGING=true`. Does not activate on install, ordinary startup, update or role change. |
| `KRILL_LINK_INGRESS_ACME_DIRECTORY` | — | Explicit private ACME directory for `krill ingress start` on the fixed application client, instead of Let's Encrypt. Must be HTTPS on a private IPv4 literal, with a path and without credentials, query or fragment. Uses TLS-ALPN-01 on the client's existing gateway and `le-alpn` in `/letsencrypt/acme-alpn.json`. Does not change the stock gateway or activate on role change. |
| `KRILL_LINK_INGRESS_ACME_CA_FILE` | — | Absolute path to a local regular PEM file containing only CA certificates, up to 64 KiB. Required with a private ACME directory. The configured roots are used for the ACME API and the app's TLS checks; system roots are not added. |
| `KRILL_LINK_INGRESS_ACME_TEST_HOURS` | `0` | Optional Traefik renewal policy override for a short-lived private test CA only: `1`–`23` hours, `0` keeps Traefik's default. This changes when Traefik checks and renews, not the CA's issued validity. |
| `KRILL_LINK_INGRESS_RELAY` | `false` | Enables ingress handling on an instance already configured as a Link relay. Only an explicitly reserved hostname for a paired peer can be published or admitted; enabling the option does not create a reservation. |
| `KRILL_GATEWAY_ACCESS_LOG` | `off` | The gateway's (Traefik's) access log: `off`, `filtered` (error statuses, retried requests and requests that took 10 s or more) or `all`. See [Timeouts and the access log](guides/domains.md#timeouts-long-responses-and-the-access-log). Changing it restarts the gateway, which blips ingress for a few seconds. |

## TLS

| Variable | Default | Purpose |
|----------|---------|---------|
| `KRILL_ACME_EMAIL` | admin email | Let's Encrypt contact. |
| `KRILL_ACME_STAGING` | `false` | Use the Let's Encrypt staging CA while testing, to stay clear of rate limits. |

## Security

| Variable | Default | Purpose |
|----------|---------|---------|
| `KRILL_SECRET_KEY` | — | Encrypts stored secrets at rest with AES-256-GCM: database passwords, registry, Git and storage credentials, webhook secrets, notification tokens, node SSH keys. The installer generates one. Empty stores them in plaintext and logs a warning at startup. **Changing the key makes existing secrets unreadable.** |
| `KRILL_COOKIE_SECURE` | `false` | Force the `Secure` flag on every cookie. **Not needed for the [panel domain](guides/domains.md#serve-the-krill-ui-on-a-domain)**: requests that arrive through it over HTTPS get secure cookies anyway. Turn it on only when a TLS proxy of your own fronts Krill; it breaks sign-in over plain `http://<ip>:8080`, and the sign-in page says so. HSTS for the panel domain is not an environment variable: it is set on the Panel domain page. |
| `KRILL_TRUST_PROXY` | `false` | Take the client IP from `X-Forwarded-For` for login rate limiting on every request. Enable **only** behind a reverse proxy of your own that sets the header — otherwise clients can forge it. Requests through Krill's own gateway are recognized without it. |
| `KRILL_ALLOW_PRIVATE_EGRESS` | `false` | Allow outbound connections to private, loopback and link-local addresses for S3 storage, registries and Git clones, and the [Observability](guides/observability.md) check. Off by default as SSRF protection; enable it for a MinIO, registry or Git server on your own network. |

## Deploys and builds

| Variable | Default | Purpose |
|----------|---------|---------|
| `KRILL_DEFAULT_MEMORY_LIMIT` | `512m` | Memory limit for any app or database instance without one of its own. Empty disables the default. |
| `KRILL_DEFAULT_CPU_LIMIT` | `1.0` | CPU limit, in cores, for any app or database instance without one of its own. Empty disables the default. |
| `KRILL_MAX_BUILDS_PER_ORG` | `2` | How many deploys one organization may have in flight at once, so one tenant can't hold the shared build queue. `0` disables the cap. |
| `KRILL_BUILD_CACHE_LIMIT` | `5gb` | BuildKit cache size kept by the periodic `docker builder prune`. Empty disables pruning. |
| `KRILL_BUILD_PRUNE_INTERVAL` | `24h` | How often the build cache is pruned. `0` disables pruning. |
| `KRILL_CONVERGE_TIMEOUT` | `180s` | How long a deploy holds the build queue waiting for new tasks to run, extended by a healthcheck's start period. A deploy still starting after it stays *running* and is watched in the background for up to 20 more minutes before it fails as a convergence timeout. |
| `KRILL_MIGRATE_TIMEOUT` | `30m` | Cap on moving a database instance's volume to another node. |

## Operations

| Variable | Default | Purpose |
|----------|---------|---------|
| `KRILL_HEALTH_POLL_INTERVAL` | `30s` | How often service health is checked for down/recovered alerts. |
| `KRILL_TELEGRAM_PROXY` | empty | Proxy for Telegram messages only: `socks5h://`, `socks5://`, `http://` or `https://` URL. Empty sends directly; an invalid value fails the sends, never the startup. See [Notifications](guides/notifications.md#7-telegram-through-a-proxy). |
| `KRILL_TERMINAL_IDLE_TIMEOUT` | `15m` | Closes an idle web-terminal session. `0` disables it. |
| `KRILL_METRICS_INTERVAL` | `30s` | How often CPU and memory are sampled. |
| `KRILL_METRICS_RETENTION` | `48h` | How long metric history is kept. |
| `KRILL_METRICS_NODE_TIMEOUT` | `10s` | Per-worker timeout when collecting stats over SSH. |

## Updates

| Variable | Default | Purpose |
|----------|---------|---------|
| `KRILL_UPDATE_CHECK_INTERVAL` | `24h` | How often Krill checks GitHub for a newer release, shown to instance admins on **Settings → Updates**. `0` disables the background check; **Check now** still works. |
| `KRILL_UPDATE_REPO` | `proshik/krill` | GitHub repository (`owner/name`) releases are read and downloaded from. |

## Agent API

| Variable | Default | Purpose |
|----------|---------|---------|
| `KRILL_AGENT_API_ENABLED` | `true` | Enables **both** the REST API (`/api/v1`) and the MCP server (`/mcp`). `false` turns both off. |
| `KRILL_MCP_SESSION_TIMEOUT` | `30m` | Closes an idle MCP session that its client never ended. `0` disables it. |
