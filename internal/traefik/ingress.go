package traefik

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"

	guard "github.com/proshik/krill/internal/traefik/ingressguard"
)

const ingressPluginArg = "--experimental.localPlugins.krillingressguard.moduleName=" + guard.Module
const ingressGuardName = "krill-ingress-guard"
const ingressProviderPoll = "--providers.http.pollInterval="
const ingressProviderReadyPollArg = ingressProviderPoll + "500ms"

func IngressCandidateArgs(endpoint string) []string {
	return []string{"--entrypoints.web.address=:80", "--entrypoints.websecure.address=:443", "--providers.http.endpoint=" + endpoint,
		ingressProviderReadyPollArg, ingressPluginArg}
}

func IngressProviderArgs(endpoint, header, token string) []string {
	return append(IngressCandidateArgs(endpoint), "--providers.http.headers."+header+"="+token)
}

// IngressPublisher protects a complete client HTTP-provider graph for one
// ingress host. Its proof key is private to this publisher and its gateway.
type IngressPublisher struct {
	host      string
	key       string
	fixed     guard.Config
	acmeStore string
}

func NewIngressPublisher(host string) (*IngressPublisher, error) {
	if host == "" {
		return nil, errors.New("missing ingress publisher host")
	}
	var key [32]byte
	rand.Read(key[:])
	return &IngressPublisher{host: host, key: hex.EncodeToString(key[:])}, nil
}

// Protect applies the guard first on every router in an owned snapshot. The
// candidate must not simultaneously load routers from another provider.
func (p *IngressPublisher) Protect(config map[string]any) (string, error) {
	return p.protect(config, rand.Text())
}

func (p *IngressPublisher) protect(config map[string]any, generation string) (string, error) {
	if config["tcp"] != nil || config["udp"] != nil {
		return "", errors.New("ingress candidate only accepts HTTP routers")
	}
	section, ok := config["http"].(map[string]any)
	if !ok {
		return "", errors.New("missing ingress HTTP graph")
	}
	routers, ok := section["routers"].(map[string]any)
	if !ok || len(routers) == 0 {
		return "", errors.New("missing ingress HTTP routers")
	}
	for name, item := range routers {
		router, ok := item.(map[string]any)
		if !ok {
			return "", fmt.Errorf("invalid ingress HTTP router %q", name)
		}
		m, ok := router["middlewares"].([]string)
		if !ok && router["middlewares"] != nil {
			return "", fmt.Errorf("invalid ingress HTTP middlewares for router %q", name)
		}
		router["middlewares"] = append([]string{ingressGuardName}, m...)
	}
	middlewares, ok := section["middlewares"].(map[string]any)
	if !ok {
		if section["middlewares"] != nil {
			return "", errors.New("invalid ingress HTTP middlewares")
		}
		middlewares = make(map[string]any)
		section["middlewares"] = middlewares
	}
	cfg := p.fixed
	cfg.Host, cfg.Generation, cfg.Key = p.host, generation, p.key
	middlewares[ingressGuardName] = map[string]any{"plugin": map[string]any{guard.Module: cfg}}
	return generation, nil
}

// Observe witnesses guard execution on the actual HTTPS listener, surrounded
// by observations of the same running, local host-mode task.
func (p *IngressPublisher) Observe(ctx context.Context, docker *client.Client, service, addr, host, endpoint string, roots *x509.CertPool) (string, string, error) {
	return p.observe(ctx, docker, service, addr, host, IngressCandidateArgs(endpoint), roots)
}

func (p *IngressPublisher) observe(ctx context.Context, docker *client.Client, service, addr, host string, args []string, roots *x509.CertPool) (string, string, error) {
	ip, port, err := net.SplitHostPort(addr)
	if err != nil || port != "443" || host != p.host || !localIngressIP(ip) {
		return "", "", errors.New("invalid ingress gateway witness target")
	}
	info, err := docker.Info(ctx)
	if err != nil {
		return "", "", err
	}
	spec, _, err := docker.ServiceInspectWithRaw(ctx, service, swarm.ServiceInspectOptions{})
	if err != nil {
		return "", "", err
	}
	if spec.ID != service || spec.Spec.EndpointSpec == nil || !slices.ContainsFunc(spec.Spec.EndpointSpec.Ports, func(p swarm.PortConfig) bool {
		return p.Protocol == swarm.PortConfigProtocolTCP && p.TargetPort == 443 && p.PublishedPort == 443 && p.PublishMode == swarm.PortConfigPublishModeHost
	}) {
		return "", "", errors.New("ingress witness needs an exact host-mode 443 service")
	}
	before, err := servingIngressTask(ctx, docker, service, info.Swarm.NodeID, ip, args)
	if err != nil {
		return "", "", err
	}
	gen, err := p.probe(ctx, addr, roots)
	if err != nil {
		return "", "", err
	}
	after, err := servingIngressTask(ctx, docker, service, info.Swarm.NodeID, ip, args)
	if err != nil || before != after {
		return "", "", errors.New("ingress serving task changed during observation")
	}
	return after, gen, nil
}

func localIngressIP(ip string) bool {
	want, err := netip.ParseAddr(ip)
	if err != nil || want.IsUnspecified() {
		return false
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, addr := range addrs {
		p, err := netip.ParsePrefix(addr.String())
		if err == nil && p.Addr().Unmap() == want.Unmap() {
			return true
		}
	}
	return false
}

func servingIngressTask(ctx context.Context, docker *client.Client, service, node, ip string, args []string) (string, error) {
	tasks, err := docker.TaskList(ctx, swarm.TaskListOptions{Filters: filters.NewArgs(
		filters.Arg("service", service), filters.Arg("desired-state", "running"),
	)})
	if err != nil {
		return "", err
	}
	if len(tasks) != 1 || node == "" || tasks[0].NodeID != node || tasks[0].ServiceID != service ||
		tasks[0].Status.State != swarm.TaskStateRunning || tasks[0].Status.ContainerStatus == nil {
		return "", errors.New("ingress gateway does not have one local running task")
	}
	task := tasks[0]
	box, err := docker.ContainerInspect(ctx, task.Status.ContainerStatus.ContainerID)
	if err != nil {
		return "", err
	}
	image := ""
	if task.Spec.ContainerSpec != nil {
		image, _, _ = strings.Cut(task.Spec.ContainerSpec.Image, "@")
	}
	if image != "traefik:"+TraefikVersion || box.Config == nil || !slices.Equal(box.Config.Cmd, args) || slices.ContainsFunc(box.Config.Env, func(v string) bool {
		return strings.HasPrefix(v, "TRAEFIK_")
	}) || len(box.Mounts) != 1 || box.Mounts[0].Destination != "/plugins-local" || box.Mounts[0].RW {
		return "", errors.New("ingress gateway is not the isolated HTTP-provider candidate")
	}
	if box.State != nil && box.State.Running && box.Config.Labels["com.docker.swarm.task.id"] == task.ID && box.NetworkSettings != nil {
		for _, published := range box.NetworkSettings.Ports["443/tcp"] {
			if published.HostPort == "443" && publishesIngressIP(published.HostIP, ip) {
				return task.ID, nil
			}
		}
	}
	return "", errors.New("ingress gateway task is not serving the requested address")
}

func publishesIngressIP(bind, target string) bool {
	binding, err := netip.ParseAddr(bind)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(target)
	return err == nil && (binding.Unmap() == ip.Unmap() || (binding.IsUnspecified() && binding.Is4() == ip.Unmap().Is4()))
}

func (p *IngressPublisher) probe(ctx context.Context, addr string, roots *x509.CertPool) (string, error) {
	return p.probePinned(ctx, addr, roots, [32]byte{})
}

func (p *IngressPublisher) probePinned(ctx context.Context, addr string, roots *x509.CertPool, leaf [32]byte) (string, error) {
	return p.probeOperation(ctx, addr, roots, leaf, "")
}

func (p *IngressPublisher) probeOperation(ctx context.Context, addr string, roots *x509.CertPool, leaf [32]byte, op string) (string, error) {
	var random [16]byte
	rand.Read(random[:])
	nonce := hex.EncodeToString(random[:])
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+p.host+"/", nil)
	if err != nil {
		return "", err
	}
	request, response := "request", "response"
	if op != "" {
		req.Header.Set(guard.OperationHeader, op)
		request += "/" + op
		response += "/" + op
	}
	req.Header.Set(guard.NonceHeader, nonce+"."+guard.Sign(p.key, request, nonce, p.host, ""))
	transport := &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12, VerifyConnection: func(cs tls.ConnectionState) error {
			if leaf != [32]byte{} && sha256.Sum256(cs.PeerCertificates[0].Raw) != leaf {
				return errors.New("ingress gateway leaf changed")
			}
			if p.acmeStore != "" {
				return matchPublicACMELeaf(p.acmeStore, p.host, cs.PeerCertificates[0].Raw)
			}
			return nil
		}},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
	}
	c := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	gen := resp.Header.Get(guard.GenerationHeader)
	if resp.StatusCode != http.StatusNoContent || gen == "" ||
		!hmac.Equal([]byte(resp.Header.Get(guard.ProofHeader)), []byte(guard.Sign(p.key, response, nonce, p.host, gen))) {
		return "", errors.New("ingress gateway did not prove guarded generation")
	}
	return gen, nil
}
