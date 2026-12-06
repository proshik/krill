---
id: KRL-051
title: Принимать HTTPS-трафик приложений напрямую на рабочем узле Swarm
kind: feature
status: backlog
priority: 2
component: krill
depends_on: []
touches:
  - tasks/KRL-051-worker-https-ingress.md
  - cmd/krill/main.go
  - internal/traefik/**
  - internal/docker/**
  - internal/hostshare/**
  - internal/deploy/deployer*.go
  - internal/deploy/store.go
  - internal/server/server.go
  - internal/server/node*.go
  - internal/server/domain*.go
  - internal/web/templates/nodes*.go
  - internal/web/templates/nodes.templ
  - internal/web/templates/app_domains*.go
  - internal/web/templates/app_domains.templ
  - internal/web/i18n/en.go
  - internal/web/i18n/ru.go
  - internal/database/migrations/**
  - internal/database/queries/cluster_nodes.sql
  - internal/database/queries/domains.sql
  - internal/database/gen/**
  - docs/internals/cluster.md
  - docs/internals/networking.md
  - docs/guides/domains.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-06"
---

## Goal

On a fresh Krill install with one Swarm, keep the manager and panel in one
region and run a Krill-managed HTTPS gateway on a chosen worker in another
region, alongside the workers running replicas of a webhook bot. App placement
and the public entry point are configured independently. Krill manages routing
and TLS without a hand-configured reverse proxy such as Caddy.

## Acceptance

- [ ] WHEN an instance operator opens Nodes THEN they can configure the worker
      gateway and see its node, public address and operational state; an org
      admin without instance privileges cannot manage it there.
- [ ] WHEN an org admin configures a public domain for their own app THEN they
      can select the available worker gateway without changing replica placement,
      see its address for the DNS record they must create, and see the domain's
      certificate status. Changing replica placement does not reassign the domain.
- [ ] WHEN public DNS for `hooks.example.com` points to the selected worker THEN
      that worker serves HTTPS on `:443` (`:80` only if needed by the chosen
      certificate issuance method). Krill manages the domain's routing rules and
      certificate. The webhook reaches healthy replicas on different workers
      over the private Swarm network, using one public URL and certificate, with
      no published ports required on the replicas.
- [ ] WHEN the bot receives a webhook or calls the Bot API THEN neither traffic
      path uses the manager as a proxy or goes through Krill Link. Bot API
      requests use the normal outbound path of the node running the replica.
- [ ] WHEN a request reaches the worker gateway THEN it serves only public
      domains assigned to it and preserves existing domain access restrictions
      and tenant isolation without silently weakening them. The worker gateway
      has no access to the manager's Docker socket or Docker API.
- [ ] WHEN one replica becomes unavailable and another stays healthy THEN the
      same webhook URL remains served by a healthy replica. WHEN the worker
      gateway itself fails THEN the webhook is unavailable, the UI shows the
      failure, and traffic does not automatically fall back to the manager.
- [ ] WHEN no worker gateway is assigned to a domain THEN the default manager
      gateway serves it as before. The manager gateway and panel keep their
      existing behavior whether or not the worker gateway is configured.

## Checks

- In an isolated multi-node Swarm, configure one worker gateway and run healthy
  replicas on different workers, with at least one backend on a worker other
  than the gateway node. Verify HTTPS at the worker, certificate and webhook
  delivery over the private network without published app ports. Verify ingress
  does not transit the manager or serve the assigned host there, and outbound
  Bot API traffic uses the replica node's normal egress without the manager or
  Link. Use a test webhook receiver and a stub Bot API for this check.
- Make one replica unavailable, then separately take the worker gateway down.
  Verify continued delivery in the first case and no delivery, no manager
  fallback and a visible failure state in the second.
- Exercise Nodes and app Domains in a browser, including role and tenant
  boundaries, independent placement, displayed DNS address and certificate state.
  Verify that the worker gateway cannot reach the manager's Docker API or socket,
  that unassigned domains are not served there, and that configured path rules,
  basic auth and IP allowlists are still enforced. Regression-check the default
  manager gateway and panel with and without a worker gateway configured.
- Public DNS, real ACME issuance and delivery of a real Telegram webhook require
  separate live acceptance with the operator's permission; they are not part of
  the isolated checks above.

## Limits / non-goals

One worker gateway for regional ingress in the first version, within one Krill
install and one Swarm. No gateway HA, automatic DNS, topology map changes,
Agent API changes, or Krill Link ingress or egress changes. No guarantee of
cross-region network stability and no prescribed gateway implementation or
load-balancing mechanism.

## Context

- `internal/traefik/bootstrap.go:153–196` defines the current gateway: Traefik's
  Swarm provider reads the local Docker socket, the service publishes 80/443 in
  host mode, and `node.role==manager` constrains placement.
- [Cluster internals](../docs/internals/cluster.md#multi-server-cluster) describes
  the single-install model and the operator-only Nodes page (`internal/server/server.go:481–486`).
  App placement is saved separately (`internal/server/app_handlers.go:302–361`):
  `internal/deploy/deployer.go:1282–1293` constrains pin/global modes to the
  selected node set, and `internal/docker/spec.go:106–114` maps the pin mode's
  replica spread preference to `node.id`.
- [Networking internals](../docs/internals/networking.md#domainstls) describes
  existing domain routing and TLS. `internal/server/domain_handlers.go:381–398`
  converts domain rows to Traefik labels and updates them on the app service.
- [KRL-005](KRL-005-link-ingress.md) is an adjacent scenario, not a dependency:
  it tunnels HTTPS between two Krill installations; this task serves HTTPS
  directly on a worker within one installation.
- Cross-region operation and delivery of a real Telegram webhook have not been
  verified for this feature.
