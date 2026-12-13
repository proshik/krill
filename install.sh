#!/bin/sh
# Krill installer — host binary + systemd, Dokploy-style one-liner.
#
#   curl -sSL https://raw.githubusercontent.com/proshik/krill/master/install.sh | sudo sh
#
# What it does (idempotent — re-run to upgrade):
#   1. Verify root + Linux + a supported CPU arch (amd64/arm64).
#   2. Install Docker (official convenience script) if missing.
#   3. Initialize a single-node Docker Swarm if not already a manager.
#   4. Generate /etc/krill/krill.env (secrets created once, preserved on re-run;
#      written BEFORE Postgres so the password can never desync from the volume).
#   5. Run a loopback-only Postgres container for Krill's own state, on its own
#      Docker network isolated from build/app containers (and verify the
#      configured password actually opens it).
#   6. Download the krill binary from the GitHub Release (checksum-verified).
#   7. Install + start a systemd service.
#   8. Print the admin URL and one-time credentials.
#
# Environment overrides (all optional):
#   KRILL_REPO            owner/repo to pull releases from   (default proshik/krill)
#   KRILL_VERSION         release tag to install, e.g. v0.1.0 (default latest)
#   KRILL_BINARY          path to a krill binary already on the host (skips the
#                         download — useful for an air-gapped host or a custom build)
#   KRILL_SKIP_VERIFY     "1" installs a downloaded binary even when the release
#                         has no checksums.txt (default: refuse — fail closed)
#   KRILL_DOMAIN          base domain (sets KRILL_BASE_DOMAIN)
#   KRILL_ACME_EMAIL      Let's Encrypt contact email
#   KRILL_ADVERTISE_ADDR  Swarm advertise address (default: auto-detected IP)
set -eu

KRILL_REPO="${KRILL_REPO:-proshik/krill}"
KRILL_VERSION="${KRILL_VERSION:-latest}"
ENV_FILE="/etc/krill/krill.env"
BIN_PATH="/usr/local/bin/krill"
UNIT_PATH="/etc/systemd/system/krill.service"
PG_CONTAINER="krill-postgres"
PG_IMAGE="postgres:17-alpine"
PG_NETWORK="krill-state"

info() { printf '\033[1;32m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m warn:\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31merror:\033[0m %s\n' "$*" >&2; exit 1; }

need_cmd() { command -v "$1" >/dev/null 2>&1; }

# rand_hex N — N bytes of randomness as a lowercase hex string.
rand_hex() {
	n="$1"
	if need_cmd openssl; then
		openssl rand -hex "$n"
	else
		head -c "$n" /dev/urandom | od -An -tx1 | tr -d ' \n'
	fi
}

# mask_dsn DSN — echo a postgres DSN with its password replaced by *** for
# safe display/logging. A DSN without a password is echoed unchanged.
mask_dsn() {
	printf '%s\n' "$1" | sed -E 's#(://[^:/@]+):[^@]*@#\1:***@#'
}

# preflight_external_db DSN — verify an external Postgres DSN is reachable
# (throwaway psql container; Docker is a precondition). Fail-closed: die on
# failure. --network host so a DSN targeting the host's own loopback works too.
preflight_external_db() {
	# Pull the psql image up front (external mode skips §5's pull) so a slow or
	# failed image pull is not silently misreported as a DB connection error.
	if ! docker image inspect "$PG_IMAGE" >/dev/null 2>&1; then
		info "Pulling $PG_IMAGE (for the connectivity check) ..."
		docker pull "$PG_IMAGE" >/dev/null 2>&1 || die "failed to pull $PG_IMAGE (needed for the database connectivity check)"
	fi
	info "Verifying external database connectivity ($(mask_dsn "$1")) ..."
	if ! docker run --rm --network host "$PG_IMAGE" \
		psql "$1" -qAtc 'select 1' >/dev/null 2>&1; then
		die "cannot connect to the external database ($(mask_dsn "$1")): check host, credentials, and sslmode (managed providers usually need sslmode=require)"
	fi
	info "External database reachable."
}

# ensure_state_network — create the dedicated network for the control-plane
# Postgres container (idempotent). The container must not share the default
# bridge with build containers: anything on that bridge can reach it by IP,
# and the loopback-only port publish does not stop that (it only blocks
# connections from outside the host).
ensure_state_network() {
	docker network inspect "$PG_NETWORK" >/dev/null 2>&1 ||
		docker network create "$PG_NETWORK" >/dev/null || die "failed to create the $PG_NETWORK network"
}

# pg_on_state_network — true if $PG_CONTAINER is currently attached to
# $PG_NETWORK.
pg_on_state_network() {
	docker inspect -f '{{json .NetworkSettings.Networks}}' "$PG_CONTAINER" 2>/dev/null | grep -q "\"$PG_NETWORK\""
}

# start_pg_container — (re)create the control-plane Postgres container on
# $PG_NETWORK, loopback-published. Assumes $PG_PW is set and the container
# name is free (any previous container must already be removed by the caller).
start_pg_container() {
	docker run -d --name "$PG_CONTAINER" --restart unless-stopped \
		--network "$PG_NETWORK" \
		-e POSTGRES_USER=krill -e POSTGRES_PASSWORD="$PG_PW" -e POSTGRES_DB=krill \
		-v krill-pg-data:/var/lib/postgresql/data \
		-p 127.0.0.1:5432:5432 "$PG_IMAGE" >/dev/null || die "failed to start Postgres"
}

# detect_overlay_mtu ADDR — print the overlay MTU a swarm advertised on ADDR
# needs (the MTU of ADDR's interface minus 50 bytes of VXLAN), or nothing when
# Docker's default of 1450 already fits (a 1500-byte interface or larger) or
# the interface cannot be read. A WireGuard tunnel (MTU 1420) yields 1370.
detect_overlay_mtu() {
	_dev="$(ip -o addr show 2>/dev/null | awk -v a="$1" '{split($4,p,"/"); if (p[1]==a) {print $2; exit}}')"
	[ -n "$_dev" ] || return 0
	_mtu="$(cat "/sys/class/net/$_dev/mtu" 2>/dev/null)"
	case "$_mtu" in '' | *[!0-9]*) return 0 ;; esac
	[ "$_mtu" -lt 1500 ] && echo $((_mtu - 50))
	return 0
}

# persist_advertise_addr FILE ADDR — append KRILL_ADVERTISE_ADDR=ADDR to FILE
# unless FILE already sets it (a value the operator put there by hand wins) or
# ADDR is empty. Idempotent: a second run is a no-op. An upgrade keeps the env
# file verbatim, so without this an install made before the address was
# persisted would stay unable to add a worker however often it is upgraded.
persist_advertise_addr() {
	[ -n "$2" ] || return 0
	grep -q '^KRILL_ADVERTISE_ADDR=' "$1" 2>/dev/null && return 0
	# A file whose last line has no trailing newline would glue the new
	# assignment onto it and corrupt both.
	if [ -s "$1" ] && [ -n "$(tail -c1 "$1")" ]; then
		echo >>"$1"
	fi
	echo "KRILL_ADVERTISE_ADDR=$2" >>"$1"
	info "Recorded KRILL_ADVERTISE_ADDR=$2 in $1."
}

# Library mode: when sourced by the test harness (KRILL_LIB_ONLY=1), stop here
# after defining functions — do not run the installer's side effects.
if [ "${KRILL_LIB_ONLY:-}" = "1" ]; then
	# `return` works when sourced; `exit` is the fallback when executed. The
	# linter cannot tell the two apart and reports the fallback as unreachable.
	# shellcheck disable=SC2317
	return 0 2>/dev/null || exit 0
fi

# --- 1. Preconditions --------------------------------------------------------
[ "$(id -u)" = "0" ] || die "must run as root (pipe to 'sudo sh')"
[ "$(uname -s)" = "Linux" ] || die "Krill installs on Linux only"

case "$(uname -m)" in
	x86_64 | amd64) ARCH="amd64" ;;
	aarch64 | arm64) ARCH="arm64" ;;
	*) die "unsupported architecture: $(uname -m) (need x86_64 or aarch64)" ;;
esac

need_cmd curl || die "curl is required"

UPGRADE="no"
[ -f "$ENV_FILE" ] && UPGRADE="yes"
if [ "$UPGRADE" = "yes" ]; then
	info "Existing install detected ($ENV_FILE) — upgrading (state and secrets preserved)."
else
	info "Fresh install."
fi

# --- 2. Docker ---------------------------------------------------------------
if ! need_cmd docker; then
	info "Docker not found — installing via get.docker.com ..."
	curl -fsSL https://get.docker.com | sh || die "Docker install failed"
fi
docker info >/dev/null 2>&1 || die "Docker daemon is not running"

# --- 3. Swarm ----------------------------------------------------------------
# ADVERTISE is resolved in BOTH branches because it is persisted to krill.env
# below: the app reads it to build the `docker swarm join <addr>:2377` command
# for workers and to keep the manager in the firewall allowlist. Installing onto
# a host whose swarm someone else initialized (another PaaS, a manual
# `docker swarm init`) takes the first branch, so the address has to be read
# back from Docker there rather than left unset.
if [ "$(docker info --format '{{.Swarm.LocalNodeState}}' 2>/dev/null)" = "active" ] &&
	[ "$(docker info --format '{{.Swarm.ControlAvailable}}' 2>/dev/null)" = "true" ]; then
	ADVERTISE="${KRILL_ADVERTISE_ADDR:-$(docker info --format '{{.Swarm.NodeAddr}}' 2>/dev/null)}"
	info "Swarm already active (this node is a manager, advertise-addr ${ADVERTISE:-unknown})."
else
	ADVERTISE="${KRILL_ADVERTISE_ADDR:-}"
	if [ -z "$ADVERTISE" ]; then
		ADVERTISE="$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="src"){print $(i+1); exit}}')"
		[ -z "$ADVERTISE" ] && ADVERTISE="$(hostname -I 2>/dev/null | awk '{print $1}')"
	fi
	[ -n "$ADVERTISE" ] || die "could not detect an advertise address; set KRILL_ADVERTISE_ADDR"
	info "Initializing Swarm (advertise-addr $ADVERTISE) ..."
	docker swarm init --advertise-addr "$ADVERTISE" >/dev/null || die "swarm init failed"
	# `--advertise-addr` also accepts an interface name (e.g. wg0), which is
	# useless to a worker dialing `<addr>:2377`. Persist the IP swarm actually
	# resolved it to; fall back to the input only if Docker does not report one.
	NODE_ADDR="$(docker info --format '{{.Swarm.NodeAddr}}' 2>/dev/null)"
	[ -n "$NODE_ADDR" ] && ADVERTISE="$NODE_ADDR"
fi

# --- 4. Config ---------------------------------------------------------------
# Written BEFORE Postgres initializes its data volume: the password persisted in
# krill.env and the password baked into krill-pg-data can then never diverge,
# even if a fresh install dies halfway and is re-run (the env file doubles as
# the upgrade marker, so the re-run reuses the same secrets).
mkdir -p /etc/krill
# MANAGE_PG: whether this installer runs the local krill-postgres container. On a
# fresh install it always does. On upgrade it does ONLY if the configured DB URL
# still points at the local loopback container — if the operator repointed
# KRILL_DATABASE_URL at an external/managed Postgres, leave it alone.
MANAGE_PG="yes"
if [ "$UPGRADE" = "yes" ]; then
	info "Keeping existing $ENV_FILE (secrets unchanged)."
	ADMIN_EMAIL="$(sed -n 's#^KRILL_ADMIN_EMAIL=##p' "$ENV_FILE")"
	if grep -Eq '^KRILL_DATABASE_URL=postgres://krill:[^@]+@127\.0\.0\.1:5432/krill' "$ENV_FILE"; then
		PG_PW="$(sed -n 's#^KRILL_DATABASE_URL=postgres://krill:\([^@]*\)@.*#\1#p' "$ENV_FILE")"
	else
		MANAGE_PG="no"
		info "KRILL_DATABASE_URL points at an external database — skipping local Postgres management."
	fi
else
	if [ -n "${KRILL_DATABASE_URL:-}" ]; then
		# External/managed Postgres: verify reachability BEFORE writing the env
		# file (which doubles as the upgrade marker), then use the DSN verbatim.
		MANAGE_PG="no"
		DB_URL="$KRILL_DATABASE_URL"
		preflight_external_db "$DB_URL"
		info "Using external database for Krill state (skipping local Postgres)."
	else
		# Local bundled Postgres (default): generate a loopback DSN + password.
		PG_PW="$(rand_hex 16)"
		DB_URL="postgres://krill:${PG_PW}@127.0.0.1:5432/krill?sslmode=disable"
	fi
	# Overlay networks are created at first start and keep their MTU, so this
	# is decided here, once. An explicit KRILL_OVERLAY_MTU wins.
	OVERLAY_MTU="${KRILL_OVERLAY_MTU:-$(detect_overlay_mtu "${ADVERTISE:-}")}"
	[ -n "$OVERLAY_MTU" ] && info "Overlay networks will use MTU $OVERLAY_MTU (the swarm interface is smaller than 1500 bytes)."
	ADMIN_EMAIL="admin@krill.local"
	[ -n "${KRILL_DOMAIN:-}" ] && ADMIN_EMAIL="admin@${KRILL_DOMAIN}"
	ADMIN_PW="$(rand_hex 12)"
	SECRET_KEY="$(rand_hex 32)"
	umask 077
	{
		echo "KRILL_DATABASE_URL=${DB_URL}"
		echo "KRILL_ADMIN_EMAIL=${ADMIN_EMAIL}"
		echo "KRILL_ADMIN_PASSWORD=${ADMIN_PW}"
		echo "KRILL_SECRET_KEY=${SECRET_KEY}"
		[ -n "${KRILL_DOMAIN:-}" ] && echo "KRILL_BASE_DOMAIN=${KRILL_DOMAIN}"
		[ -n "${KRILL_ACME_EMAIL:-}" ] && echo "KRILL_ACME_EMAIL=${KRILL_ACME_EMAIL}"
		# Without this the Nodes page cannot add a worker at all: the app has no
		# address to put in `docker swarm join`, and the firewall allowlist loses
		# the manager. Detected above even when nobody passed it.
		[ -n "${ADVERTISE:-}" ] && echo "KRILL_ADVERTISE_ADDR=${ADVERTISE}"
		[ -n "$OVERLAY_MTU" ] && echo "KRILL_OVERLAY_MTU=${OVERLAY_MTU}"
		echo "KRILL_LISTEN_ADDR=:8080"
		# First boot is over plain http://<ip>:8080, where secure cookies would
		# be dropped and break login. Leave it false: once the UI is served on
		# its own domain (Settings -> Panel domain), Krill marks cookies Secure by
		# itself for every request that arrives there over HTTPS. Set it to true
		# only behind a TLS proxy of your own.
		echo "KRILL_COOKIE_SECURE=false"
	} >"$ENV_FILE"
	chmod 0600 "$ENV_FILE"
fi

# Backfill for installs made before KRILL_ADVERTISE_ADDR was persisted (a fresh
# install already wrote it above, so this is a no-op there).
persist_advertise_addr "$ENV_FILE" "${ADVERTISE:-}"

# --- 5. State Postgres -------------------------------------------------------
if [ "$MANAGE_PG" = "yes" ]; then
	ensure_state_network
	if [ "$(docker inspect -f '{{.State.Running}}' "$PG_CONTAINER" 2>/dev/null)" = "true" ]; then
		if pg_on_state_network; then
			info "Postgres container '$PG_CONTAINER' already running on $PG_NETWORK."
		else
			# Existing installs had the container on the default bridge, which build
			# containers also use. Recreate it on the isolated network; the data
			# lives in the krill-pg-data volume, not the container.
			info "Moving $PG_CONTAINER onto the $PG_NETWORK network (recreating the container; data is preserved) ..."
			docker rm -f "$PG_CONTAINER" >/dev/null || die "failed to remove $PG_CONTAINER to migrate it onto $PG_NETWORK"
			start_pg_container
		fi
	else
		# Remove a stopped leftover so the run below doesn't clash on the name.
		docker rm -f "$PG_CONTAINER" >/dev/null 2>&1 || true
		info "Starting Postgres ($PG_IMAGE, loopback-only) ..."
		start_pg_container
	fi

	info "Waiting for Postgres to accept connections ..."
	i=0
	until docker exec "$PG_CONTAINER" pg_isready -U krill -q >/dev/null 2>&1; do
		i=$((i + 1))
		[ "$i" -ge 60 ] && die "Postgres did not become ready in time"
		sleep 1
	done

	# Verify the configured password actually opens the database (over TCP — local
	# socket auth is trust, so it would not test the password). A krill-pg-data
	# volume initialized by an older failed run can hold a different password;
	# failing loud here beats letting the krill service crash-loop on auth errors.
	if ! docker exec -e PGPASSWORD="$PG_PW" "$PG_CONTAINER" \
		psql -h 127.0.0.1 -U krill -d krill -qAtc 'select 1' >/dev/null 2>&1; then
		die "Postgres rejected the password from $ENV_FILE — the krill-pg-data volume was initialized with a different password.
Either restore the original $ENV_FILE, or reset the state DB (DESTROYS krill's own data):
  docker rm -f $PG_CONTAINER && docker volume rm krill-pg-data
then re-run this installer."
	fi
fi

# --- 6. Binary ---------------------------------------------------------------
if [ -n "${KRILL_BINARY:-}" ]; then
	# Use a binary already present on this host (e.g. scp'd in) — skip download.
	[ -f "$KRILL_BINARY" ] || die "KRILL_BINARY=$KRILL_BINARY not found"
	info "Installing krill from local binary $KRILL_BINARY ..."
	install -m 0755 "$KRILL_BINARY" "$BIN_PATH"
	# A krill.prev left by an earlier update from the UI may be several
	# releases old, or even newer than what was just installed; the rollback
	# guarantee covers only the release right before the running one.
	rm -f "$BIN_PATH.prev"
else
	if [ "$KRILL_VERSION" = "latest" ]; then
		BASE_URL="https://github.com/$KRILL_REPO/releases/latest/download"
	else
		BASE_URL="https://github.com/$KRILL_REPO/releases/download/$KRILL_VERSION"
	fi
	ASSET="krill-linux-$ARCH"
	TMP="$(mktemp -d)"
	trap 'rm -rf "$TMP"' EXIT

	info "Downloading $ASSET ($KRILL_VERSION) ..."
	curl -fsSL "$BASE_URL/$ASSET" -o "$TMP/krill" || die "failed to download $ASSET"

	# Fail CLOSED: this binary runs as root with the Docker socket. A missing
	# checksums.txt or entry means something is off in the supply chain — the
	# one moment verification must block, not warn. KRILL_SKIP_VERIFY=1 is the
	# deliberate escape hatch for forks/private setups without checksums.
	if [ "${KRILL_SKIP_VERIFY:-}" = "1" ]; then
		warn "KRILL_SKIP_VERIFY=1 — installing WITHOUT checksum verification"
	else
		curl -fsSL "$BASE_URL/checksums.txt" -o "$TMP/checksums.txt" 2>/dev/null ||
			die "checksums.txt not found in the release — refusing to install an unverified binary (set KRILL_SKIP_VERIFY=1 to override)"
		want="$(awk -v a="$ASSET" '$2==a {print $1}' "$TMP/checksums.txt")"
		[ -n "$want" ] || die "checksums.txt has no entry for $ASSET — refusing to install an unverified binary (set KRILL_SKIP_VERIFY=1 to override)"
		if need_cmd sha256sum; then
			got="$(sha256sum "$TMP/krill" | awk '{print $1}')"
		else
			got="$(shasum -a 256 "$TMP/krill" | awk '{print $1}')"
		fi
		[ "$want" = "$got" ] || die "checksum mismatch for $ASSET (expected $want, got $got)"
		info "Checksum verified."
	fi

	install -m 0755 "$TMP/krill" "$BIN_PATH"
	# See above: a krill.prev from an earlier UI update is no longer the
	# previous release.
	rm -f "$BIN_PATH.prev"
fi

# --- 7. systemd unit ---------------------------------------------------------
# StartLimitIntervalSec=0 disables systemd's default start-rate limit (5 starts
# in 10s). A Krill that fails fast right after boot — Postgres still starting,
# or a broken upgrade — would otherwise land in "failed" after a handful of
# quick restarts, and Restart=always stops applying; with no limit it just
# keeps retrying every RestartSec until the dependency comes up or the operator
# intervenes.
cat >"$UNIT_PATH" <<EOF
[Unit]
Description=Krill control plane
After=docker.service network-online.target
Requires=docker.service
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
User=root
EnvironmentFile=${ENV_FILE}
ExecStart=${BIN_PATH}
Restart=always
RestartSec=2
# Hardening: krill runs as root for the docker socket, but these cheaply shrink
# what a post-exploitation foothold could reach. (Root + socket stays
# root-equivalent regardless — this only blocks suid/home/persistent-tmp tricks.)
NoNewPrivileges=true
PrivateTmp=true
ProtectHome=read-only
ProtectKernelTunables=true
RestrictSUIDSGID=true

[Install]
WantedBy=multi-user.target
EOF

cat >/etc/systemd/system/krill-ingress-recovery.service <<EOF
[Unit]
Description=Krill ingress trial recovery
After=docker.service
Requires=docker.service
ConditionPathExists=/var/lib/krill/ingress/trial
StartLimitIntervalSec=0

[Service]
Type=exec
User=root
ExecStart=${BIN_PATH} ingress-recover
Restart=on-failure
RestartSec=2
NoNewPrivileges=true
ProtectHome=read-only
ProtectKernelTunables=true

[Install]
WantedBy=multi-user.target
EOF

# --- 8. Start ----------------------------------------------------------------
info "Starting krill service ..."
systemctl daemon-reload
systemctl enable krill >/dev/null 2>&1 || true
systemctl enable krill-ingress-recovery.service >/dev/null
# restart (not just enable --now) so an upgrade actually picks up the new binary.
systemctl restart krill

# --- Summary -----------------------------------------------------------------
IP="$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="src"){print $(i+1); exit}}')"
[ -z "$IP" ] && IP="$(hostname -I 2>/dev/null | awk '{print $1}')"
echo
info "Krill is running."
if [ "$MANAGE_PG" = "no" ] && [ "$UPGRADE" = "no" ]; then
	echo "  State:  external database ($(mask_dsn "$DB_URL"))"
fi
echo "  URL:    http://${IP:-<server-ip>}:8080"
echo "  Login:  ${ADMIN_EMAIL}"
if [ "$UPGRADE" = "yes" ]; then
	echo "  Password unchanged (see ${ENV_FILE})."
else
	echo "  Password: ${ADMIN_PW}    <-- shown once; stored in ${ENV_FILE}"
fi
echo
echo "Next steps:"
echo "  1. Point an A record for the UI's domain (e.g. krill.example.com) at this"
echo "     server (${IP:-<server-ip>}); ports 80 and 443 must be reachable."
echo "  2. In Krill open Settings -> Panel domain, enter the domain, then open it"
echo "     over HTTPS, sign in there and confirm. http://${IP:-<server-ip>}:8080"
echo "     keeps working until you do, and afterwards until you close it."
echo "  Do not set KRILL_COOKIE_SECURE=true for this: it breaks sign-in over"
echo "  http://<ip>:8080, and the panel domain does not need it."
echo
echo "Logs:    journalctl -u krill -f"
echo "Upgrade: re-run this installer."
