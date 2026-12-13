-- name: LockLinkIngressPeers :many
SELECT id, name FROM link_peers
WHERE name = ANY(sqlc.arg(names)::text[])
ORDER BY id FOR KEY SHARE;

-- name: UpsertLinkIngressHost :exec
INSERT INTO link_ingress_hosts (host, peer_id, allowed_ips) VALUES ($1, $2, $3)
ON CONFLICT (host) DO UPDATE SET (peer_id, allowed_ips) = (excluded.peer_id, excluded.allowed_ips)
WHERE (link_ingress_hosts.peer_id, link_ingress_hosts.allowed_ips)
    IS DISTINCT FROM (excluded.peer_id, excluded.allowed_ips);

-- name: DeleteLinkIngressHostsExcept :exec
DELETE FROM link_ingress_hosts WHERE host <> ALL(sqlc.arg(hosts)::text[]);

-- name: ListRelayIngressReservations :many
SELECT h.host, h.peer_id, h.allowed_ips FROM link_ingress_hosts h
JOIN link_settings s ON s.id AND s.role = 'relay';
