#!/usr/bin/env bash
set -euo pipefail
umask 077

fixture=$(dirname "$0")
test_name=${1:-TestIngressPathThroughPairedLink}
package='link'
worker_lab=0
lifecycle=0
delivery=0
release_gate=0
full_suite=0
case "$test_name" in
    make-test) full_suite=1 ;;
    TestIngressPathThroughPairedLink|TestProductIngressOnPairedServices|TestClientRouteParity|TestIngressUpstreamTLSIdentity) ;;
    TestIngressWorkerTLSHelper|TestIngressWorkerTLSRetirement|TestProductIngressWorkerHelper) worker_lab=1 ;;
    TestClientIngressSnapshotProvider|TestSwarmBackendAddressLifetime) package='server' ;;
    TestIngressGatewayTrial) package='traefik' ;;
    TestClientIngressReplicaLifecycle) package='server'; worker_lab=1; lifecycle=1 ;;
    TestIngressHelperImageDelivery) package='server'; worker_lab=1; lifecycle=1; delivery=1 ;;
    TestIngressLocalReleaseCandidate) package='server'; worker_lab=1; lifecycle=1; delivery=1; release_gate=1 ;;
    *) exit 2 ;;
esac
repo=$(git rev-parse --show-toplevel)
parent="$HOME/.local/state/krill/task-archives/KRL-005"
archive=$(mktemp -d "$parent/link-path.XXXXXXXX")
name="fixture-link-path-${archive##*.}"
label="krill.fixture.link-path=$name"
box='' worker='' relay='' bridge='' volume='' worker_volume='' relay_volume='' relay_exec=''
outer_dns=() nested_dns=()
if ((release_gate)); then
    outer_dns=(--dns=127.0.0.1)
    nested_dns=(--dns=127.0.0.1)
fi
socket="unix://$HOME/.colima/default/docker.sock"
unset DOCKER_HOST DOCKER_CONTEXT DOCKER_TLS_VERIFY DOCKER_CERT_PATH
outer() { docker --host "$socket" "$@"; }
inner() { outer exec "$box" docker --host unix:///var/run/docker.sock "$@"; }

snapshot() {
    local ids id task container
    ids=$(outer service ls -q) || return
    while IFS= read -r id; do
        if [[ -n $id ]]; then
            outer service inspect --format '{{.ID}} {{.Version.Index}}' "$id" || return
        fi
    done <<< "$(sort <<< "$ids")" > "$1-services.txt" || return
    outer service ps --no-trunc --filter desired-state=running -q krill-traefik | sort > "$1-gateway.txt" || return
    [[ -s $1-gateway.txt ]] || return 1
    while IFS= read -r id; do
        task=$(outer inspect --type task --format '{{.ID}} {{.ServiceID}} {{.Status.State}} {{.Status.ContainerStatus.ContainerID}}' "$id") || return
        container=${task##* }
        [[ $task = *" running $container" && -n $container ]] || return 1
        printf '%s\n' "$task"
        outer inspect --type container --format '{{.ID}} {{.Image}} {{.State.Running}} {{.State.StartedAt}}' "$container" || return
    done < "$1-gateway.txt" > "$1-gateway-tasks.txt"
}

cleanup() {
    local rc=${1:-$?} audit=0 current
    trap - EXIT
    set +e
    if [[ -n $relay ]]; then
        if [[ -n $relay_exec ]]; then
            outer exec "$relay" sh -c 'if read -r pid < /lab/relay-test.pid; then kill -TERM "$pid"; fi' || audit=1
            wait "$relay_exec"
            local relay_exit=$?
            printf 'relay harness exit=%d\n' "$relay_exit"
            if ((relay_exit)); then audit=1; fi
        fi
        outer logs "$relay" > "$archive/relay-dind.log" 2>&1
        outer exec "$relay" docker service logs --tail 80 krill-traefik > "$archive/relay-gateway.log" 2>&1
        outer rm -f -v "$relay" || audit=1
    fi
    if [[ -n $worker ]]; then
        outer logs "$worker" > "$archive/worker-dind.log" 2>&1
        outer exec "$worker" docker ps -a --no-trunc > "$archive/worker-inventory.log" 2>&1
        outer rm -f -v "$worker" || audit=1
    fi
    if [[ -n $box ]]; then
        outer logs "$box" > "$archive/dind.log" 2>&1
        # shellcheck disable=SC2016
        outer exec "$box" timeout -k 2 12 sh -c '
            docker service ls
            docker ps -a --format "{{.ID}} {{.Names}} {{.Status}} {{.Ports}}"
            for name in fixture-ingress-relay fixture-parity-legacy fixture-parity-candidate fixture-worker-traefik; do
                if docker container inspect --format "{{.ID}}" "$name" >/dev/null 2>&1; then
                    docker logs --tail 80 "$name"
                fi
            done
            for name in fixture-ingress-client fixture-publisher-gateway fixture-worker-app krill-traefik; do
                if docker service inspect --format "{{.ID}}" "$name" >/dev/null 2>&1; then
                    docker service ps --no-trunc "$name"
                    docker service logs --tail 40 "$name"
                fi
            done
        ' > "$archive/inner-inventory.log" 2>&1
        outer rm -f -v "$box" || audit=1
    fi
    if [[ -n $bridge ]]; then outer network rm "$bridge" || audit=1; fi
    if [[ -n $volume ]]; then
        current=$(outer volume ls -q --filter "name=$volume") && [[ -z $current ]] || audit=1
    fi
    if [[ -n $worker_volume ]]; then
        current=$(outer volume ls -q --filter "name=$worker_volume") && [[ -z $current ]] || audit=1
    fi
    if [[ -n $relay_volume ]]; then
        current=$(outer volume ls -q --filter "name=$relay_volume") && [[ -z $current ]] || audit=1
    fi
    current=$(outer ps -aq --filter "label=$label") && [[ -z $current ]] || audit=1
    current=$(outer network ls -q --filter "label=$label") && [[ -z $current ]] || audit=1
    snapshot "$archive/after" &&
        diff -u "$archive/before-services.txt" "$archive/after-services.txt" &&
        diff -u "$archive/before-gateway-tasks.txt" "$archive/after-gateway-tasks.txt" || audit=1
    rm -f "$archive/link-path.test" "$archive/gatefixture" "$archive/worker-host.test" "$archive/worker-krill" \
        "$archive/helper-linux-arm64" "$archive/helper-linux-amd64" "$archive/helper-previous" || audit=1
    printf 'cleanup/external baseline exit=%d\n' "$audit"
    if ((rc == 0 && audit != 0)); then rc=1; fi
    printf 'runner exit=%d\n' "$rc"
    exit "$rc"
}

printf 'Private run archive: %s\n' "$archive"
exec > "$archive/run.log" 2>&1
printf 'Command: bash %q %q\n' "$0" "$test_name"
trap 'cleanup' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
snapshot "$archive/before"
cp "$0" "$repo/internal/link/ingress_path_integration_test.go" "$repo/internal/link/ingress_product_integration_test.go" "$archive/"
images=(traefik:v3.6.1 postgres:16-alpine testcontainers/ryuk:0.13.0)
if ((full_suite)); then
    images+=(pgsty/silo:RELEASE.2026-10-26T00-00-00Z)
fi
if [[ $test_name = TestIngressGatewayTrial ]]; then
    images+=(traefik/whoami:v1.12.0)
    cp "$repo"/internal/traefik/ingress_trial*.go "$repo/internal/docker/ingress_gateway_test.go" "$archive/"
elif [[ $test_name = TestClientRouteParity ]]; then
    images+=(traefik/whoami:v1.12.0)
    cp "$repo/internal/link/ingress_parity_integration_test.go" "$archive/"
elif [[ $test_name = TestIngressUpstreamTLSIdentity ]]; then
    cp "$repo/internal/link/ingress_upstream_tls_integration_test.go" "$archive/"
elif ((delivery)); then
    images=(registry:2.8.3 testcontainers/ryuk:0.13.0)
    cp "$repo/internal/server/client_ingress_helper_delivery_integration_test.go" \
        "$repo/internal/server/client_ingress_lifecycle_integration_test.go" \
        "$repo/internal/server/client_ingress_provider_integration_test.go" \
        "$repo/internal/link/ingress_helper_session.go" "$repo/internal/docker/ingress_worker.go" \
        "$fixture/server/main.go" "$archive/"
    if ((release_gate)); then
        images+=(traefik:v3.6.1 postgres:16-alpine traefik/whoami:v1.12.0)
        git rev-parse HEAD
        cp "$repo/internal/server/client_ingress_release_gate_integration_test.go" "$repo/cmd/krill/main.go" \
            "$repo/internal/config/config.go" "$repo/internal/traefik/bootstrap.go" "$repo/internal/link/service.go" \
            "$repo/internal/server/server.go" "$repo/internal/server/client_ingress_provider.go" "$archive/"
    fi
elif ((lifecycle)); then
    cp "$repo/internal/server/client_ingress_lifecycle_integration_test.go" "$repo/internal/server/client_ingress_provider"*.go \
        "$repo/internal/link/ingress_replicas.go" "$repo/internal/docker/ingress_worker.go" \
        "$repo/internal/deploy/deployer.go" "$repo/internal/deploy/stop.go" \
        "$repo/internal/traefik/ingress_snapshot.go" "$fixture/server/main.go" "$archive/"
elif ((worker_lab)); then
    cp "$repo/internal/link/ingress_worker_tls_integration_test.go" "$repo/internal/link/ingress_worker_tls_process_integration_test.go" "$archive/"
elif [[ $package = server ]]; then
    images+=(traefik/whoami:v1.12.0)
    cp "$repo/internal/server/client_ingress_provider_integration_test.go" "$archive/"
fi
outer image inspect --format '{{.ID}} {{.Os}}/{{.Architecture}} {{join .RepoTags ","}}' docker:28-dind "${images[@]}"
arch=$(outer info --format '{{.Architecture}}')
case "$arch" in
    aarch64|arm64) arch=arm64 ;;
    x86_64|amd64) arch=amd64 ;;
    *) printf 'Unsupported fixture architecture: %s\n' "$arch"; exit 1 ;;
esac
go_root=$(GOPROXY=off GOTOOLCHAIN=go1.26.11 go env GOROOT)
if ((!full_suite)); then
    CGO_ENABLED=0 GOOS=linux GOARCH=$arch GOENV=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off \
        "$go_root/bin/go" test -mod=readonly -c -tags=integration -o "$archive/link-path.test" "./internal/$package"
fi
if [[ $test_name = TestProductIngressOnPairedServices ]] || ((lifecycle)); then
    cp "$fixture/server/main.go" "$archive/gatefixture.go"
    CGO_ENABLED=0 GOOS=linux GOARCH=$arch GOENV=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off \
        "$go_root/bin/go" build -mod=readonly -o "$archive/gatefixture" ./internal/traefik/testdata/ingressgate/server
fi
if ((worker_lab && !lifecycle)); then
    CGO_ENABLED=0 GOENV=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off \
        "$go_root/bin/go" test -mod=readonly -c -tags=integration -o "$archive/worker-host.test" ./internal/link
fi
if ((delivery)); then
    build_helper() {
        local target=$1 build=$2 output=$3
        printf 'Build fixture helper: GOOS=linux GOARCH=%s VERSION=%s output=%s\n' "$target" "$build" "${output##*/}"
        CGO_ENABLED=0 GOOS=linux GOARCH=$target GOENV=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off \
            "$go_root/bin/go" build -mod=readonly -trimpath \
            -ldflags "-s -w -X github.com/proshik/krill/internal/buildinfo.Version=$build" -o "$output" ./cmd/krill
    }
    for target in arm64 amd64; do build_helper "$target" fixture-current "$archive/helper-linux-$target"; done
    build_helper "$arch" fixture-previous "$archive/helper-previous"
    shasum -a 256 "$archive"/helper-*
elif [[ $test_name = TestProductIngressWorkerHelper ]] || ((lifecycle)); then
    cp "$repo"/internal/link/ingress_helper*.go "$repo/internal/docker/ingress_worker.go" \
        "$repo/internal/server/client_ingress_provider.go" "$repo/internal/traefik/app_graph.go" "$repo/cmd/krill/main.go" "$archive/"
    CGO_ENABLED=0 GOOS=linux GOARCH=$arch GOENV=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off \
        "$go_root/bin/go" build -mod=readonly -o "$archive/worker-krill" ./cmd/krill
    shasum -a 256 "$archive/worker-krill"
fi
bridge=$(outer network create --driver bridge --internal --label "$label" "$name")
box=$(outer create --pull=never --privileged --network "$bridge" --label "$label" --name "$name" \
    ${outer_dns[@]+"${outer_dns[@]}"} --entrypoint dockerd docker:28-dind --host=unix:///var/run/docker.sock --storage-driver=vfs \
    ${nested_dns[@]+"${nested_dns[@]}"})
volume=$(outer inspect --format '{{range .Mounts}}{{if eq .Type "volume"}}{{.Name}}{{end}}{{end}}' "$box")
[[ $(outer network inspect --format '{{.Driver}} {{.Internal}}' "$bridge") = 'bridge true' ]]
actual=$(outer inspect --format '{{.HostConfig.NetworkMode}} {{json .HostConfig.PortBindings}} {{json .HostConfig.Binds}} {{range .Mounts}}{{.Type}} {{end}}' "$box")
printf 'outer namespace=%s network/ports/binds/mount-types=%s\n' "$box" "$actual"
[[ $actual = "$bridge {} null volume " ]]
outer start "$box" >/dev/null
for _ in {1..60}; do
    if inner info --format 'nested engine={{.ServerVersion}} driver={{.Driver}} swarm={{.Swarm.LocalNodeState}}' > "$archive/engine.txt" 2>&1; then break; fi
    sleep .5
done
grep -E '^nested engine=.* driver=vfs swarm=inactive$' "$archive/engine.txt"
fixture_ip=$(outer inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$box")
[[ -n $fixture_ip ]]
outer image save "${images[@]}" | outer exec -i "$box" docker --host unix:///var/run/docker.sock image load
inner swarm init --advertise-addr "$fixture_ip" >/dev/null
outer exec "$box" mkdir /lab
if ((full_suite)); then
    outer exec "$box" mkdir /lab/repo
    outer cp "$go_root/lib/time/zoneinfo.zip" "$box:/lab/zoneinfo.zip"
    git ls-files --cached --others --exclude-standard -z | COPYFILE_DISABLE=1 tar -cf - --null -T - | outer exec -i "$box" tar -C /lab/repo -xf -
    cat > "$archive/nested-test.sh" <<'SCRIPT'
#!/usr/bin/env bash
set -euo pipefail
outer() { docker --host "$KRILL_SUITE_SOCKET" "$@"; }
box=$KRILL_SUITE_BOX
[[ $(outer inspect --format '{{index .Config.Labels "krill.fixture.link-path"}}' "$box") = "$KRILL_SUITE_LABEL" ]]
[[ $PWD = "$KRILL_SUITE_REPO" || $PWD = "$KRILL_SUITE_REPO/"* ]]
workdir="/lab/repo${PWD#"$KRILL_SUITE_REPO"}"
run=$(outer exec "$box" mktemp -d /lab/test.XXXXXXXX)
trap 'outer exec "$box" rm -f "$run/test"; outer exec "$box" rmdir "$run"' EXIT
outer cp "$1" "$box:$run/test"
shift
outer exec -w "$workdir" -e DOCKER_HOST=unix:///var/run/docker.sock -e ZONEINFO=/lab/zoneinfo.zip \
    -e TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock -e TESTCONTAINERS_HOST_OVERRIDE=127.0.0.1 \
    "$box" "$run/test" "$@"
SCRIPT
    chmod 0700 "$archive/nested-test.sh"
    export KRILL_SUITE_SOCKET="$socket" KRILL_SUITE_BOX="$box" KRILL_SUITE_LABEL="$name" KRILL_SUITE_REPO="$repo"
    set -x
    PATH="$go_root/bin:$PATH" CGO_ENABLED=0 GOOS=linux GOARCH="$arch" GOENV=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off \
        GOFLAGS="-mod=readonly -p=2 -exec=$archive/nested-test.sh" \
        make test TC_ENV='DOCKER_HOST=unix:///var/run/docker.sock TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock'
    set +x
    cleanup 0
fi
if ((worker_lab)); then
    if ((lifecycle)); then
        worker=$(outer create --pull=never --privileged --network "$bridge" --label "$label" --name "$name-worker" \
            ${outer_dns[@]+"${outer_dns[@]}"} -e DOCKER_TLS_CERTDIR=/certs -e DOCKER_TLS_SAN=DNS:fixture-worker \
            docker:28-dind --storage-driver=vfs ${nested_dns[@]+"${nested_dns[@]}"})
    else
        worker=$(outer create --pull=never --privileged --network "$bridge" --label "$label" --name "$name-worker" \
            --entrypoint dockerd docker:28-dind --host=unix:///var/run/docker.sock --storage-driver=vfs)
    fi
    worker_volume=$(outer inspect --format '{{range .Mounts}}{{if eq .Type "volume"}}{{.Name}}{{end}}{{end}}' "$worker")
    actual=$(outer inspect --format '{{.HostConfig.NetworkMode}} {{json .HostConfig.PortBindings}} {{json .HostConfig.Binds}} {{range .Mounts}}{{.Type}} {{end}}' "$worker")
    printf 'worker outer namespace=%s network/ports/binds/mount-types=%s\n' "$worker" "$actual"
    [[ $actual = "$bridge {} null volume " ]]
    outer start "$worker" >/dev/null
    worker_docker() { outer exec "$worker" docker --host unix:///var/run/docker.sock "$@"; }
    for _ in {1..60}; do
        if worker_docker info --format 'nested engine={{.ServerVersion}} driver={{.Driver}} swarm={{.Swarm.LocalNodeState}}' > "$archive/worker-engine.txt" 2>&1; then break; fi
        sleep .5
    done
    grep -E '^nested engine=.* driver=vfs swarm=inactive$' "$archive/worker-engine.txt"
    worker_ip=$(outer inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$worker")
    [[ -n $worker_ip && $worker_ip != "$fixture_ip" ]]
    worker_token=$(inner swarm join-token -q worker)
    worker_docker swarm join --advertise-addr "$worker_ip" --token "$worker_token" "$fixture_ip:2377"
    unset worker_token
    if ((lifecycle)); then
        outer exec "$box" mkdir -m 0700 /lab/worker-tls
        outer exec "$worker" tar -C /certs/client -cf - ca.pem cert.pem key.pem |
            outer exec -i "$box" tar -C /lab/worker-tls -xf -
        outer exec "$box" mkdir -p /lab/app/usr/local/bin
        outer cp "$archive/gatefixture" "$box:/lab/app/usr/local/bin/fixture-app"
        outer exec "$box" chmod 0555 /lab/app/usr/local/bin/fixture-app
        outer exec "$box" tar -C /lab/app -cf - usr |
            outer exec -i "$box" docker image import --change 'ENTRYPOINT ["/usr/local/bin/fixture-app"]' - fixture-app:local
        inner image save fixture-app:local | outer exec -i "$worker" docker image load
    else
        outer image save traefik:v3.6.1 | outer exec -i "$worker" docker --host unix:///var/run/docker.sock image load
    fi
    outer exec "$worker" mkdir /lab
    if ((!lifecycle)); then
        outer cp "$archive/link-path.test" "$box:/lab/link-path.test"
        outer cp "$archive/link-path.test" "$worker:/lab/link-path.test"
    fi
    if ((delivery)); then
        registry_certs="/etc/docker/certs.d/$fixture_ip:5000"
        outer exec "$box" mkdir -m 0700 /lab/delivery
        outer exec "$box" openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=fixture-registry \
            -addext "subjectAltName=IP:$fixture_ip" -addext basicConstraints=critical,CA:TRUE \
            -keyout /lab/delivery/registry.key -out /lab/delivery/registry.crt
        outer exec "$worker" mkdir -p "$registry_certs"
        outer exec "$box" tar -C /lab/delivery -cf - registry.crt |
            outer exec -i "$worker" tar -C "$registry_certs" -xf -
        outer cp "$archive/helper-linux-arm64" "$box:/lab/delivery/helper-linux-arm64"
        outer cp "$archive/helper-linux-amd64" "$box:/lab/delivery/helper-linux-amd64"
        outer cp "$archive/helper-previous" "$box:/lab/delivery/helper-previous"
        lifecycle_env+=(-e KRILL_FIXTURE_HELPER_DELIVERY=1)
    elif [[ $test_name = TestProductIngressWorkerHelper ]] || ((lifecycle)); then
        outer exec "$worker" mkdir -p /lab/runtime/usr/local/bin
        outer cp "$archive/worker-krill" "$worker:/lab/runtime/usr/local/bin/krill"
        outer exec "$worker" chmod 0555 /lab/runtime/usr/local/bin/krill
        outer exec "$worker" tar -C /lab/runtime -cf - usr | outer exec -i "$worker" docker --host unix:///var/run/docker.sock image import - fixture-krill:local
        worker_docker run --rm --pull=never --network none --entrypoint /usr/local/bin/krill fixture-krill:local --version
    fi
    if ((!lifecycle)); then
        printf 'Running worker-host.test -test.v -test.count=1 -test.timeout=155s -test.run=^%s$\n' "$test_name"
        set +e
        KRILL_WORKER_LAB_SOCKET="$socket" KRILL_WORKER_LAB_MANAGER="$box" KRILL_WORKER_LAB_WORKER="$worker" \
            KRILL_WORKER_LAB_LABEL="$label" "$archive/worker-host.test" -test.v -test.count=1 -test.timeout=155s "-test.run=^${test_name}\$"
        rc=$?
        set -e
        printf 'test exit=%d\n' "$rc"
        cleanup "$rc"
    fi
    lifecycle_env+=(-e "KRILL_FIXTURE_WORKER_IP=$worker_ip" -e "KRILL_FIXTURE_WORKER_ID=$(worker_docker info --format '{{.Swarm.NodeID}}')")
fi
if ((!delivery)) && [[ $test_name != TestIngressUpstreamTLSIdentity ]]; then
    outer cp "$fixture/plugins-local" "$box:/lab/plugins-local"
fi
if ((!delivery)) && [[ $test_name != TestIngressPathThroughPairedLink && $test_name != TestIngressUpstreamTLSIdentity ]]; then
    outer exec "$box" mkdir -p /lab/product-plugins/src
    outer cp "$repo/internal/traefik/ingressguard" "$box:/lab/product-plugins/src/krillingressguard"
fi
outer cp "$archive/link-path.test" "$box:/lab/link-path.test"
if ((release_gate)); then
    outer cp "$archive/helper-linux-$arch" "$box:/lab/krill"
    outer image save traefik/whoami:v1.12.0 | outer exec -i "$worker" docker --host unix:///var/run/docker.sock image load
    relay=$(outer create --pull=never --privileged --network "$bridge" --label "$label" --name "$name-relay" \
        --dns=127.0.0.1 --entrypoint dockerd docker:28-dind --host=unix:///var/run/docker.sock --storage-driver=vfs --dns=127.0.0.1)
    relay_volume=$(outer inspect --format '{{range .Mounts}}{{if eq .Type "volume"}}{{.Name}}{{end}}{{end}}' "$relay")
    actual=$(outer inspect --format '{{.HostConfig.NetworkMode}} {{json .HostConfig.PortBindings}} {{json .HostConfig.Binds}} {{range .Mounts}}{{.Type}} {{end}}' "$relay")
    printf 'relay outer namespace=%s network/ports/binds/mount-types=%s\n' "$relay" "$actual"
    [[ $actual = "$bridge {} null volume " ]]
    outer start "$relay" >/dev/null
    relay_docker() { outer exec "$relay" docker --host unix:///var/run/docker.sock "$@"; }
    for _ in {1..60}; do
        if relay_docker info --format 'nested engine={{.ServerVersion}} driver={{.Driver}} swarm={{.Swarm.LocalNodeState}}' > "$archive/relay-engine.txt" 2>&1; then break; fi
        sleep .5
    done
    grep -E '^nested engine=.* driver=vfs swarm=inactive$' "$archive/relay-engine.txt"
    relay_ip=$(outer inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$relay")
    [[ -n $relay_ip && $relay_ip != "$fixture_ip" && $relay_ip != "$worker_ip" ]]
    outer image save traefik:v3.6.1 postgres:16-alpine testcontainers/ryuk:0.13.0 | outer exec -i "$relay" docker image load
    relay_docker swarm init --advertise-addr "$relay_ip" >/dev/null
    outer exec "$relay" mkdir /lab
    outer cp "$archive/link-path.test" "$relay:/lab/link-path.test"
    outer cp "$archive/helper-linux-$arch" "$relay:/lab/krill"
    printf 'Running relay: /lab/link-path.test -test.v -test.timeout=155s -test.run=^TestIngressLocalReleaseRelay$\n'
    outer exec -e KRILL_INGRESS_FIXTURE=isolated-dind -e "KRILL_FIXTURE_IP=$relay_ip" -e KRILL_FIXTURE_RC_ROLE=relay \
        -e DOCKER_HOST=unix:///var/run/docker.sock -e TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock \
        -e TESTCONTAINERS_HOST_OVERRIDE=127.0.0.1 "$relay" timeout -k 5 165 \
        /lab/link-path.test -test.v -test.timeout=155s '-test.run=^TestIngressLocalReleaseRelay$' > "$archive/relay.log" 2>&1 &
    relay_exec=$!
    lifecycle_env+=(-e KRILL_FIXTURE_RC_ROLE=client -e "KRILL_FIXTURE_RELAY_IP=$relay_ip")
fi
if [[ $test_name = TestProductIngressOnPairedServices ]]; then
    outer cp "$archive/gatefixture" "$box:/lab/gatefixture"
fi
printf 'Running /lab/link-path.test -test.v -test.count=1 -test.timeout=125s -test.run=^%s$\n' "$test_name"
set +e
outer exec ${lifecycle_env[@]+"${lifecycle_env[@]}"} -e KRILL_INGRESS_FIXTURE=isolated-dind -e "KRILL_FIXTURE_IP=$fixture_ip" \
    -e DOCKER_HOST=unix:///var/run/docker.sock -e TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock \
    -e TESTCONTAINERS_HOST_OVERRIDE=127.0.0.1 "$box" timeout -k 5 135 \
    /lab/link-path.test -test.v -test.count=1 -test.timeout=125s "-test.run=^${test_name}\$"
rc=$?
set -e
printf 'test exit=%d\n' "$rc"
if ((release_gate)); then
    if outer cp "$box:/lab/release-gate-manifest.txt" "$archive/release-gate-manifest.txt"; then
        grep -E '^release=|^first_blocker=' "$archive/release-gate-manifest.txt"
    else
        printf 'release=INCONCLUSIVE (missing gate manifest)\n'
        rc=1
    fi
fi
cleanup "$rc"
