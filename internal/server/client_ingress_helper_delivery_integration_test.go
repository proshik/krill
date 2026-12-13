//go:build integration

package server_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/swarm"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/testcontainers/testcontainers-go"

	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/orgnet"
	"github.com/proshik/krill/internal/secret"
)

const deliveryRepo = "fixture/krill-helper"

func TestIngressHelperImageDelivery(t *testing.T) {
	if os.Getenv("KRILL_FIXTURE_HELPER_DELIVERY") != "1" {
		t.Skip("run with internal/traefik/testdata/ingressgate/run-link-path.sh")
	}
	ctx, managerIP := ingressProviderFixture(t)
	if os.Getenv("TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE") != "/var/run/docker.sock" || os.Getenv("TESTCONTAINERS_RYUK_DISABLED") != "" {
		t.Fatal("the fixture requires the nested socket and Ryuk")
	}
	manager := ingressFixtureEngine(t)
	remote, node := lifecycleWorker(t)
	worker, release, err := remote(ctx, node)
	providerMust(t, err)
	defer release()
	platform, err := deliveryNodePlatform(ctx, manager, worker, node)
	providerMust(t, err)
	if platform.OS != runtime.GOOS || platform.Architecture != runtime.GOARCH {
		t.Fatalf("fixture build host did not stage the worker's native platform: %+v", platform)
	}
	managerInfo, err := manager.Info(ctx)
	providerMust(t, err)
	if !managerInfo.Swarm.ControlAvailable || managerInfo.Swarm.NodeID == node {
		t.Fatal("not an independent nested Swarm manager and worker")
	}
	t.Logf("verified nested manager=%s worker=%s native=%s/%s", managerInfo.Swarm.NodeID, node, platform.OS, platform.Architecture)

	nativeArch := platform.Architecture
	otherArch := "amd64"
	if nativeArch == otherArch {
		otherArch = "arm64"
	}
	current := newDeliveryBundle(t, "fixture-current", map[string]string{
		"arm64": "/lab/delivery/helper-linux-arm64", "amd64": "/lab/delivery/helper-linux-amd64",
	})
	previous := newDeliveryBundle(t, "fixture-previous", map[string]string{nativeArch: "/lab/delivery/helper-previous"})
	reg := startDeliveryRegistry(t, ctx, manager, managerIP, os.Getenv("KRILL_FIXTURE_WORKER_IP"))
	reg.push(t, ctx, current)
	reg.push(t, ctx, previous)
	native := current.images[nativeArch]
	other := current.images[otherArch]
	if native.manifest.Digest == other.manifest.Digest || native.config.Digest == other.config.Digest ||
		current.index.Digest == native.manifest.Digest || native.manifest.Digest == native.config.Digest {
		t.Fatal("the OCI identities were not separate across document types and platforms")
	}
	index, err := reg.fetch(ctx, current.index)
	providerMust(t, err)
	alternate := oci.Platform{OS: "linux", Architecture: otherArch}
	altManifest, err := selectDeliveryManifest(current.pin, index, alternate)
	providerMust(t, err)
	if altManifest.Digest != other.manifest.Digest {
		t.Fatal("the alternate native identity was not present in the actual OCI index")
	}
	altBody, err := reg.fetch(ctx, altManifest)
	providerMust(t, err)
	providerMust(t, checkDeliveryManifest(other, altBody))
	t.Logf("OCI index=%s; %s manifest=%s config=%s (metadata only)", current.index.Digest, otherArch, altManifest.Digest, other.config.Digest)

	existing, err := manager.ServiceList(ctx, swarm.ServiceListOptions{})
	providerMust(t, err)
	const orgID, appID, appliedPort = 73, 509, 8191
	network := orgnet.Name(orgID)
	ingressDocker(t, ctx, "network", "create", "--driver", "overlay", network)
	appImage, _, err := manager.ImageInspectWithRaw(ctx, "fixture-app:local")
	providerMust(t, err)
	args := []string{"service", "create", "--quiet", "--detach=true", "--no-resolve-image", "--name", docker.ServiceName(appID),
		"--constraint", "node.id==" + node, "--network", network, "--env", "FIXTURE_APP_PORT=8191", "--env", "FIXTURE_APP_MARKER=delivery"}
	for k, v := range docker.IngressTaskLabels(orgID, appID, appliedPort, "fixture-delivery") {
		args = append(args, "--container-label", k+"="+v)
	}
	service := ingressDocker(t, ctx, append(args, appImage.ID)...)
	workerBinding := docker.NewIngressWorker(manager, remote)
	var binding docker.IngressTask
	waitIngressFixture(t, ctx, "fixture app's verified worker task", func() bool {
		tasks, err := manager.TaskList(ctx, swarm.TaskListOptions{Filters: filters.NewArgs(filters.Arg("service", service))})
		providerMust(t, err)
		for _, task := range tasks {
			if b, err := workerBinding.InspectTask(ctx, orgID, appID, network, task.ID); err == nil && b.NodeID == node {
				binding = b
				return true
			}
		}
		return false
	})
	secret.Init("disposable image delivery issuer key")
	defer secret.Init("")
	authority, err := link.NewIngressHelperAuthority(lifecycleGatewayLeaf(t).CertPEM)
	providerMust(t, err)
	starts, authorizations := 0, 0
	activate := func(resolve func() (string, error)) error {
		id, err := resolve()
		if err != nil {
			return err
		}
		starts++
		h, err := link.StartIngressHelper(ctx, workerBinding, authority, link.IngressHelperStart{
			OrgID: orgID, AppID: appID, TaskID: binding.TaskID, ImageID: id,
			Authorize: func(_ context.Context, got docker.IngressTask) error {
				authorizations++
				if got != binding {
					return errors.New("unexpected helper task binding")
				}
				return nil
			},
		})
		if err != nil {
			return err
		}
		defer h.Close()
		ep, err := h.Endpoint(ctx, orgID, appID)
		providerMust(t, err)
		c, err := worker.ContainerInspect(ctx, h.ContainerID())
		providerMust(t, err)
		if c.Image != id || c.HostConfig.NetworkMode != "container:"+container.NetworkMode(binding.ContainerID) || ep.Binding != binding || ep.ServerName == "" {
			t.Fatal("native helper did not attest the selected image and exact app task")
		}
		t.Logf("native helper handshake/grant ACK: image=%s task=%s identity=%s", c.Image, binding.TaskID, ep.ServerName)
		providerMust(t, h.Revoke(ctx))
		providerMust(t, h.Cleanup(ctx))
		if _, err := worker.ContainerInspect(ctx, c.ID); !errdefs.IsNotFound(err) {
			t.Fatalf("exact helper was not removed: %v", err)
		}
		return nil
	}
	absent := func(cli *dockerclient.Client, ref string) {
		t.Helper()
		if _, _, err := cli.ImageInspectWithRaw(ctx, ref); !errdefs.IsNotFound(err) {
			t.Fatalf("image %s not conclusively absent: %v", ref, err)
		}
	}
	deny := func(name, reason string, resolve func() (string, error)) {
		t.Helper()
		beforeStarts, beforeAuth := starts, authorizations
		err := activate(resolve)
		if err == nil || !strings.Contains(err.Error(), reason) || starts != beforeStarts || authorizations != beforeAuth {
			t.Fatalf("%s did not block activation before helper/grant: %v", name, err)
		}
		all, err := worker.ContainerList(ctx, container.ListOptions{All: true,
			Filters: filters.NewArgs(filters.Arg("label", "krill.ingress.helper.task="+binding.TaskID))})
		providerMust(t, err)
		if len(all) != 0 {
			t.Fatalf("%s left a helper behind", name)
		}
		t.Logf("PASS %s: activation blocked; no helper or grant", name)
	}
	pulls := 0
	pull := func(pin deliveryPin, build string) (string, error) {
		if pin.build != build {
			return "", errors.New("incompatible release mapping")
		}
		nodePlatform, err := deliveryNodePlatform(ctx, manager, worker, binding.NodeID)
		if err != nil {
			return "", err
		}
		index, err := reg.fetch(ctx, pin.index)
		if err != nil {
			return "", fmt.Errorf("pinned index: %w", err)
		}
		manifest, err := selectDeliveryManifest(pin, index, nodePlatform)
		if err != nil {
			return "", err
		}
		body, err := reg.fetch(ctx, manifest)
		if err != nil {
			return "", err
		}
		expected := pin.images[nodePlatform.Architecture]
		if err := checkDeliveryManifest(expected, body); err != nil {
			return "", err
		}
		ref := reg.host + "/" + deliveryRepo + "@" + manifest.Digest.String()
		pulls++
		t.Logf("worker-only ImagePull ref=%s platform=%s/%s", ref, nodePlatform.OS, nodePlatform.Architecture)
		r, err := worker.ImagePull(ctx, ref, image.PullOptions{Platform: nodePlatform.OS + "/" + nodePlatform.Architecture})
		if err != nil {
			return "", err
		}
		if err := readDeliveryDockerStream(r); err != nil {
			return "", err
		}
		return inspectDeliveryID(ctx, worker, expected, nodePlatform)
	}

	absent(worker, native.config.Digest.String())
	absent(manager, native.config.Digest.String())
	cold := reg.snapshot()
	providerMust(t, activate(func() (string, error) { return pull(current.pin, current.pin.build) }))
	after := reg.snapshot()
	if pulls != 1 || after.workerRequests <= cold.workerRequests || after.workerBlobBytes <= cold.workerBlobBytes ||
		!strings.HasSuffix(after.workerManifest, "/"+native.manifest.Digest.String()) {
		t.Fatalf("worker did not pull the selected immutable manifest: %+v -> %+v (pulls=%d)", cold, after, pulls)
	}
	absent(manager, native.config.Digest.String())
	absent(worker, other.config.Digest.String())
	t.Logf("PASS cold: native %s manifest=%s config=%s worker requests=%d blob bytes=%d pulls=%d; no manager image",
		nativeArch, native.manifest.Digest, native.config.Digest, after.workerRequests-cold.workerRequests, after.workerBlobBytes-cold.workerBlobBytes, pulls)

	providerMust(t, activate(func() (string, error) { return inspectDeliveryID(ctx, worker, native, platform) }))
	if reg.snapshot() != after || pulls != 1 {
		t.Fatal("warm reuse made a registry request or pull")
	}
	t.Log("PASS warm: verified same node/platform/ID, zero registry requests and extra pulls")

	deny("wrong NodeID", "daemon NodeID mismatch", func() (string, error) {
		_, err := deliveryNodePlatform(ctx, manager, manager, node)
		return "", err
	})
	deny("wrong architecture", "platform mismatch", func() (string, error) {
		return inspectDeliveryID(ctx, worker, native, alternate)
	})
	deny("wrong pinned index", "pinned index", func() (string, error) {
		pin := current.pin
		pin.index.Digest = digest.FromString("unknown fixture index")
		return pull(pin, pin.build)
	})
	deny("wrong release", "incompatible release mapping", func() (string, error) {
		return pull(current.pin, previous.pin.build)
	})
	old := previous.images[nativeArch]
	deny("missing local image", "expected local image is absent", func() (string, error) {
		return inspectDeliveryID(ctx, worker, old, platform)
	})
	_, err = reg.fetch(ctx, previous.index)
	providerMust(t, err)
	reg.close()
	deny("unreachable local registry with no verified cache", "connection refused", func() (string, error) {
		return pull(previous.pin, previous.pin.build)
	})
	absent(worker, old.config.Digest.String())
	archive := deliveryLoadArchive(t, old)
	archiveSHA := digest.FromBytes(archive)
	offline := func(data []byte) (string, error) {
		if digest.FromBytes(data) != archiveSHA {
			return "", errors.New("offline archive checksum mismatch")
		}
		p, err := deliveryNodePlatform(ctx, manager, worker, binding.NodeID)
		if err != nil {
			return "", err
		}
		manifest, err := selectDeliveryManifest(previous.pin, previous.indexBody, p)
		if err != nil {
			return "", err
		}
		if manifest.Digest != old.manifest.Digest {
			return "", errors.New("offline manifest binding mismatch")
		}
		if err := checkDeliveryManifest(old, old.manifestBody); err != nil {
			return "", err
		}
		r, err := worker.ImageLoad(ctx, bytes.NewReader(data), dockerclient.ImageLoadWithQuiet(true))
		if err != nil {
			return "", err
		}
		if err := readDeliveryDockerStream(r.Body); err != nil {
			return "", err
		}
		return inspectDeliveryID(ctx, worker, old, p)
	}
	beforeOffline, beforeAttempts := reg.snapshot(), reg.attempts.Load()
	deny("tampered archive", "offline archive checksum mismatch", func() (string, error) {
		return offline(append(bytes.Clone(archive), 0))
	})
	absent(worker, old.config.Digest.String())
	providerMust(t, activate(func() (string, error) { return offline(archive) }))
	if reg.snapshot() != beforeOffline || reg.attempts.Load() != beforeAttempts || pulls != 1 || old.config.Digest == native.config.Digest {
		t.Fatal("offline rollback reused the wrong image or accessed the registry")
	}
	_, err = inspectDeliveryID(ctx, worker, native, platform)
	providerMust(t, err)
	absent(manager, old.config.Digest.String())
	t.Logf("PASS offline pinned previous mapping: archive=%s manifest=%s config=%s; zero registry requests; current image retained", archiveSHA, old.manifest.Digest, old.config.Digest)

	if pulls != 1 {
		t.Fatalf("unexpected Docker pull calls: %d", pulls)
	}
	providerMust(t, activate(func() (string, error) { return inspectDeliveryID(ctx, worker, native, platform) }))
	if starts != 4 || authorizations == 0 {
		t.Fatalf("unexpected successful fixture activations: starts=%d authorizations=%d", starts, authorizations)
	}
	remaining, err := manager.ServiceList(ctx, swarm.ServiceListOptions{})
	providerMust(t, err)
	rel := map[string]uint64{}
	for _, svc := range remaining {
		rel[svc.ID] = svc.Version.Index
	}
	if len(rel) != len(existing)+1 || rel[service] == 0 {
		t.Fatal("the fixture changed service ownership")
	}
	for _, svc := range existing {
		if rel[svc.ID] != svc.Version.Index {
			t.Fatal("the fixture changed an independent service")
		}
	}
	t.Logf("UNVERIFIED native %s execution; this fixture has only native %s. No gateway cutover or product image preflight.", otherArch, nativeArch)
}

func deliveryNodePlatform(ctx context.Context, manager, target *dockerclient.Client, node string) (oci.Platform, error) {
	info, err := target.Info(ctx)
	if err != nil {
		return oci.Platform{}, err
	}
	if node == "" || info.Swarm.NodeID != node {
		return oci.Platform{}, errors.New("daemon NodeID mismatch")
	}
	advertised, _, err := manager.NodeInspectWithRaw(ctx, node)
	if err != nil {
		return oci.Platform{}, err
	}
	p := oci.Platform{OS: info.OSType, Architecture: deliveryArch(info.Architecture)}
	if advertised.ID != node || advertised.Description.Platform.OS != p.OS || deliveryArch(advertised.Description.Platform.Architecture) != p.Architecture ||
		p.OS != "linux" || (p.Architecture != "amd64" && p.Architecture != "arm64") {
		return oci.Platform{}, errors.New("unknown native fixture platform")
	}
	return p, nil
}

func deliveryArch(s string) string {
	switch s {
	case "aarch64":
		return "arm64"
	case "x86_64":
		return "amd64"
	default:
		return s
	}
}

func inspectDeliveryID(ctx context.Context, cli *dockerclient.Client, artifact deliveryImage, platform oci.Platform) (string, error) {
	if artifact.platform.OS != platform.OS || artifact.platform.Architecture != platform.Architecture || artifact.platform.Variant != platform.Variant {
		return "", errors.New("fixture platform mismatch")
	}
	want := artifact.config.Digest.String()
	im, _, err := cli.ImageInspectWithRaw(ctx, want)
	if err != nil {
		return "", fmt.Errorf("expected local image is absent: %w", err)
	}
	if im.ID != want || im.Os != platform.OS || im.Architecture != platform.Architecture || im.Variant != platform.Variant {
		return "", errors.New("wrong inspected image identity or platform")
	}
	return im.ID, nil
}

func readDeliveryDockerStream(r io.ReadCloser) error {
	defer r.Close()
	d := json.NewDecoder(r)
	for {
		var event struct{ Error string }
		if err := d.Decode(&event); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if event.Error != "" {
			return errors.New(event.Error)
		}
	}
}

type deliveryImage struct {
	platform                           oci.Platform
	manifest, config, layer            oci.Descriptor
	manifestBody, configBody, blob, fs []byte
}

type deliveryPin struct {
	build  string
	index  oci.Descriptor
	images map[string]deliveryImage
}

type deliveryBundle struct {
	pin       deliveryPin
	index     oci.Descriptor
	indexBody []byte
	images    map[string]deliveryImage
}

func newDeliveryBundle(t *testing.T, build string, binaries map[string]string) deliveryBundle {
	t.Helper()
	b := deliveryBundle{images: make(map[string]deliveryImage)}
	index := oci.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: oci.MediaTypeImageIndex}
	for _, arch := range []string{"arm64", "amd64"} {
		path, ok := binaries[arch]
		if !ok {
			continue
		}
		binary, err := os.ReadFile(path)
		providerMust(t, err)
		p := oci.Platform{OS: "linux", Architecture: arch}
		fs := deliveryTar(t, map[string][]byte{"usr/local/bin/krill": binary})
		var blob bytes.Buffer
		zip := gzip.NewWriter(&blob)
		_, err = zip.Write(fs)
		providerMust(t, err)
		providerMust(t, zip.Close())
		layer := deliveryDescriptor(oci.MediaTypeImageLayerGzip, blob.Bytes())
		configBody := deliveryJSON(t, oci.Image{Platform: p,
			Config: oci.ImageConfig{Entrypoint: []string{"/usr/local/bin/krill"}, Labels: map[string]string{"org.opencontainers.image.revision": build}},
			RootFS: oci.RootFS{Type: "layers", DiffIDs: []digest.Digest{digest.FromBytes(fs)}}})
		config := deliveryDescriptor(oci.MediaTypeImageConfig, configBody)
		manifestBody := deliveryJSON(t, oci.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: oci.MediaTypeImageManifest, Config: config, Layers: []oci.Descriptor{layer}})
		manifest := deliveryDescriptor(oci.MediaTypeImageManifest, manifestBody)
		manifest.Platform = &p
		index.Manifests = append(index.Manifests, manifest)
		b.images[arch] = deliveryImage{p, manifest, config, layer, manifestBody, configBody, blob.Bytes(), fs}
	}
	b.indexBody = deliveryJSON(t, index)
	b.index = deliveryDescriptor(oci.MediaTypeImageIndex, b.indexBody)
	b.pin = deliveryPin{build, b.index, b.images}
	return b
}

func selectDeliveryManifest(pin deliveryPin, body []byte, platform oci.Platform) (oci.Descriptor, error) {
	var index oci.Index
	if !deliveryMatches(pin.index, body) || json.Unmarshal(body, &index) != nil || index.MediaType != oci.MediaTypeImageIndex || index.SchemaVersion != 2 {
		return oci.Descriptor{}, errors.New("wrong OCI index identity")
	}
	want, ok := pin.images[platform.Architecture]
	if !ok {
		return oci.Descriptor{}, errors.New("platform not in trusted fixture mapping")
	}
	var found oci.Descriptor
	for _, d := range index.Manifests {
		p := d.Platform
		if p != nil && p.OS == platform.OS && p.Architecture == platform.Architecture && p.Variant == platform.Variant {
			if found.Digest != "" || d.Digest != want.manifest.Digest || d.MediaType != want.manifest.MediaType || d.Size != want.manifest.Size {
				return oci.Descriptor{}, errors.New("ambiguous or wrong platform manifest")
			}
			found = d
		}
	}
	if found.Digest == "" {
		return oci.Descriptor{}, errors.New("no matching platform manifest")
	}
	return found, nil
}

func checkDeliveryManifest(expected deliveryImage, body []byte) error {
	var m oci.Manifest
	if !deliveryMatches(expected.manifest, body) || json.Unmarshal(body, &m) != nil || m.MediaType != oci.MediaTypeImageManifest ||
		m.Config.Digest != expected.config.Digest || m.Config.Size != expected.config.Size || m.Config.MediaType != oci.MediaTypeImageConfig {
		return errors.New("wrong manifest or config identity")
	}
	return nil
}

func deliveryLoadArchive(t *testing.T, a deliveryImage) []byte {
	t.Helper()
	cfg := a.config.Digest.Encoded() + ".json"
	entries := []struct {
		Config   string
		Layers   []string
		RepoTags []string
	}{{Config: cfg, Layers: []string{"layer.tar"}}}
	return deliveryTar(t, map[string][]byte{"manifest.json": deliveryJSON(t, entries), cfg: a.configBody, "layer.tar": a.fs})
}

func deliveryDescriptor(kind string, body []byte) oci.Descriptor {
	return oci.Descriptor{MediaType: kind, Digest: digest.FromBytes(body), Size: int64(len(body))}
}

func deliveryMatches(d oci.Descriptor, body []byte) bool {
	return int64(len(body)) == d.Size && digest.FromBytes(body) == d.Digest
}

func deliveryJSON(t *testing.T, value any) []byte {
	t.Helper()
	body, err := json.Marshal(value)
	providerMust(t, err)
	return body
}

func deliveryTar(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for name, body := range files {
		providerMust(t, w.WriteHeader(&tar.Header{Name: name, Mode: 0555, Size: int64(len(body))}))
		_, err := w.Write(body)
		providerMust(t, err)
	}
	providerMust(t, w.Close())
	return buf.Bytes()
}

type deliveryRegistry struct {
	host     string
	client   *http.Client
	server   *http.Server
	attempts atomic.Int64
	mu       sync.Mutex
	traffic  deliveryRegistryTraffic
}

type deliveryRegistryTraffic struct {
	requests, workerRequests int
	workerManifest           string
	workerBlobBytes          int64
}

func startDeliveryRegistry(t *testing.T, ctx context.Context, manager *dockerclient.Client, managerIP, workerIP string) *deliveryRegistry {
	t.Helper()
	for _, ref := range []string{"registry:2.8.3", "testcontainers/ryuk:0.13.0"} {
		_, _, err := manager.ImageInspectWithRaw(ctx, ref)
		providerMust(t, err)
	}
	reg, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{Started: true,
		ContainerRequest: testcontainers.ContainerRequest{Image: "registry:2.8.3", NetworkMode: "host",
			Env: map[string]string{"REGISTRY_HTTP_ADDR": "127.0.0.1:5001", "REGISTRY_HTTP_RELATIVEURLS": "true"},
		},
	})
	if reg != nil {
		t.Cleanup(func() { providerMust(t, testcontainers.TerminateContainer(reg)) })
	}
	providerMust(t, err)
	reaper, err := manager.ContainerList(ctx, container.ListOptions{Filters: filters.NewArgs(filters.Arg("label", "org.testcontainers.ryuk=true"))})
	providerMust(t, err)
	if len(reaper) == 0 {
		t.Fatal("Ryuk is not running on the nested manager")
	}
	t.Log("Ryuk running on the nested manager")
	backend := &url.URL{Scheme: "http", Host: "127.0.0.1:5001"}
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	local := &http.Client{Transport: transport, Timeout: time.Second}
	waitIngressFixture(t, ctx, "loopback fixture registry", func() bool {
		r, err := local.Get(backend.String() + "/v2/")
		if err != nil {
			return false
		}
		defer r.Body.Close()
		return r.StatusCode == http.StatusOK
	})
	certPath := "/lab/delivery/registry.crt"
	cert, err := tls.LoadX509KeyPair(certPath, "/lab/delivery/registry.key")
	providerMust(t, err)
	pem, err := os.ReadFile(certPath)
	providerMust(t, err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("invalid fixture registry CA")
	}
	host := net.JoinHostPort(managerIP, "5000")
	clientTransport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	t.Cleanup(clientTransport.CloseIdleConnections)
	gate := &deliveryRegistry{host: host, client: &http.Client{Transport: clientTransport, Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	proxy := httputil.NewSingleHostReverseProxy(backend)
	proxy.Transport = transport
	gate.server = &http.Server{ReadHeaderTimeout: 3 * time.Second, TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip, _, _ := net.SplitHostPort(r.RemoteAddr)
			if r.Host != host || (ip != managerIP && ip != workerIP) || !strings.HasPrefix(r.URL.Path, "/v2/") {
				http.NotFound(w, r)
				return
			}
			gate.mu.Lock()
			gate.traffic.requests++
			fromWorker := ip == workerIP
			if fromWorker {
				gate.traffic.workerRequests++
				if strings.Contains(r.URL.Path, "/manifests/") {
					gate.traffic.workerManifest = r.URL.Path
				}
			}
			gate.mu.Unlock()
			count := &deliveryResponse{ResponseWriter: w}
			proxy.ServeHTTP(count, r)
			if fromWorker && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
				gate.mu.Lock()
				gate.traffic.workerBlobBytes += count.bytes
				gate.mu.Unlock()
			}
		})}
	l, err := net.Listen("tcp", host)
	providerMust(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := gate.server.ServeTLS(l, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("fixture TLS registry gateway: %v", err)
		}
	}()
	t.Cleanup(func() { gate.close(); <-done })
	return gate
}

type deliveryResponse struct {
	http.ResponseWriter
	bytes int64
}

func (w *deliveryResponse) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (r *deliveryRegistry) close() { _ = r.server.Close() }

func (r *deliveryRegistry) snapshot() deliveryRegistryTraffic {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.traffic
}

func (r *deliveryRegistry) request(ctx context.Context, method, path, contentType string, body []byte) (*http.Response, error) {
	p, err := url.ParseRequestURI(path)
	if err != nil || p.Host != "" || !strings.HasPrefix(p.Path, "/v2/"+deliveryRepo+"/") {
		return nil, errors.New("unexpected fixture registry path")
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+r.host+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if method == http.MethodGet {
		req.Header.Set("Accept", contentType)
	} else {
		req.Header.Set("Content-Type", contentType)
	}
	r.attempts.Add(1)
	return r.client.Do(req)
}

func (r *deliveryRegistry) push(t *testing.T, ctx context.Context, b deliveryBundle) {
	t.Helper()
	check := func(resp *http.Response, err error, code int) *http.Response {
		t.Helper()
		providerMust(t, err)
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		providerMust(t, err)
		if resp.StatusCode != code {
			t.Fatalf("registry fixture expected %d, got %d: %s", code, resp.StatusCode, body)
		}
		return resp
	}
	pushBlob := func(d oci.Descriptor, data []byte) {
		resp, err := r.request(ctx, http.MethodPost, "/v2/"+deliveryRepo+"/blobs/uploads/", "application/octet-stream", nil)
		loc := check(resp, err, http.StatusAccepted).Header.Get("Location")
		u, err := url.Parse(loc)
		providerMust(t, err)
		if u.IsAbs() || u.Host != "" {
			t.Fatal("registry upload escaped its local endpoint")
		}
		q := u.Query()
		q.Set("digest", d.Digest.String())
		u.RawQuery = q.Encode()
		resp, err = r.request(ctx, http.MethodPut, u.RequestURI(), "application/octet-stream", data)
		check(resp, err, http.StatusCreated)
	}
	pushManifest := func(d oci.Descriptor, data []byte) {
		resp, err := r.request(ctx, http.MethodPut, "/v2/"+deliveryRepo+"/manifests/"+d.Digest.String(), d.MediaType, data)
		got := check(resp, err, http.StatusCreated).Header.Get("Docker-Content-Digest")
		if got != d.Digest.String() {
			t.Fatalf("registry stored the wrong manifest digest %q", got)
		}
	}
	for _, a := range b.images {
		pushBlob(a.config, a.configBody)
		pushBlob(a.layer, a.blob)
		pushManifest(a.manifest, a.manifestBody)
	}
	pushManifest(b.index, b.indexBody)
}

func (r *deliveryRegistry) fetch(ctx context.Context, desc oci.Descriptor) ([]byte, error) {
	resp, err := r.request(ctx, http.MethodGet, "/v2/"+deliveryRepo+"/manifests/"+desc.Digest.String(), desc.MediaType, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("registry HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if !deliveryMatches(desc, body) || resp.Header.Get("Docker-Content-Digest") != desc.Digest.String() {
		return nil, errors.New("registry content does not match the pinned digest")
	}
	return body, nil
}
