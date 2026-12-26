package main

import (
	"archive/tar"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	krillapi "github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/buildinfo"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/hostshare"
	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/orgnet"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/traefik"
)

func openIngressDB(ctx context.Context, cfg config.Config, plan traefik.InstalledIngressPlan) (*pgxpool.Pool, panel.Tokens, string, error) {
	var tokens panel.Tokens
	upstream, err := panel.Upstream(cfg.AdvertiseAddr, cfg.ListenAddr)
	if err != nil || upstream+panel.ProviderPath != plan.LegacyURL || !ingressUsesLocalDocker(cfg.DockerHost) || cfg.SecretKey == "" {
		return nil, tokens, "", errors.New("ingress requires the running installation's local provider, Docker and encryption configuration")
	}
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, tokens, "", errors.New("cannot open the installed ingress database")
	}
	row, err := db.New(pool).GetPanelGateway(ctx)
	var key string
	if err == nil {
		key, err = secret.Dec(row.Secret)
		if err == nil && key != "" {
			tokens = panel.DeriveTokens(key)
		}
	}
	if err != nil || !panel.Matches(tokens.Provider, plan.Token) {
		pool.Close()
		return nil, panel.Tokens{}, "", errors.New("configuration does not own the running gateway provider")
	}
	return pool, tokens, key, nil
}

func fixedIngressDomain(ctx context.Context, pool *pgxpool.Pool, host string, viaRelay bool) (domain db.Domain, org int64, err error) {
	err = pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		q := db.New(tx)
		var appID int64
		if err := tx.QueryRow(ctx, `SELECT d.application_id FROM domains d WHERE d.host=$1 AND NOT EXISTS (
			SELECT 1 FROM domains other WHERE other.host=d.host AND other.id<>d.id)`, host).Scan(&appID); err != nil {
			return errors.New("fixed ingress requires one exclusive application domain on the selected host")
		}
		domains, err := q.ListDomainsByApplicationIDs(ctx, []int64{appID})
		if err != nil || len(domains) != 1 || !server.FixedIngressDomain(domains[0], host) || domains[0].ViaRelay != viaRelay {
			return errors.New("fixed ingress requires one unrestricted exposed HTTPS route on the specified host")
		}
		app, err := q.GetLinkEgressAppPath(ctx, appID)
		if err != nil {
			return err
		}
		domain, org = domains[0], app.OrgID
		return nil
	})
	return
}

func verifyFixedIngressTask(ctx context.Context, api *client.Client, prep *link.IngressReplicaPreparation, worker *docker.IngressWorker, domain db.Domain, org int64, baseline traefik.LegacyIngressGateway) (docker.IngressTask, error) {
	var zero docker.IngressTask
	if _, err := prep.Prepare(ctx); err != nil {
		return zero, err
	}
	bindings, err := worker.IngressReplicas(ctx, org, domain.ApplicationID, orgnet.Name(org))
	if err != nil || len(bindings) != 1 || !prep.OwnsRevision(bindings[0]) {
		return zero, errors.Join(errors.New("fixed ingress needs exactly one running task from an explicit prepared deploy"), err)
	}
	b := bindings[0]
	services, err := api.ServiceList(ctx, swarm.ServiceListOptions{})
	if err != nil {
		return zero, errors.New("fixed ingress could not enumerate the Swarm services")
	}
	var gateway, app bool
	for _, svc := range services {
		switch svc.ID {
		case baseline.Service:
			gateway = true
			attached := false
			for _, n := range svc.Spec.TaskTemplate.Networks {
				attached = attached || n.Target == b.Network || n.Target == b.NetworkID
			}
			if !attached {
				return zero, errors.New("gateway is not attached to the verified application network")
			}
		case b.ServiceID:
			app = true
			if svc.Spec.EndpointSpec != nil && len(svc.Spec.EndpointSpec.Ports) != 0 {
				return zero, errors.New("fixed ingress does not support application published ports")
			}
			want := traefik.AppLabels(docker.ServiceName(domain.ApplicationID), []traefik.Domain{{Host: domain.Host, TLS: true, Exposed: true}}, int32(b.Port), b.Network, nil)
			for k, v := range want {
				if svc.Spec.Labels[k] != v {
					return zero, errors.New("installed application labels do not match the applied ingress route")
				}
			}
			for k, v := range svc.Spec.Labels {
				if strings.HasPrefix(strings.ToLower(k), "traefik.") && want[k] != v {
					return zero, errors.New("fixed ingress found another live application route")
				}
			}
		}
	}
	if !gateway || !app {
		return zero, errors.New("fixed ingress gateway or selected application service disappeared")
	}
	return b, nil
}

func fixedLegacyApps(ctx context.Context, api *client.Client, gateway, selected string, wanted []server.IngressLegacyApp) ([]traefik.HTTPApp, error) {
	services, err := api.ServiceList(ctx, swarm.ServiceListOptions{})
	if err != nil {
		return nil, err
	}
	byName := make(map[string]swarm.Service, len(services))
	var gatewaySpec *swarm.ServiceSpec
	for _, svc := range services {
		if svc.ID == gateway {
			gatewaySpec = &svc.Spec
		}
		if _, duplicate := byName[svc.Spec.Name]; duplicate {
			return nil, errors.New("duplicate Swarm service name in legacy inventory")
		}
		byName[svc.Spec.Name] = svc
	}
	if gatewaySpec == nil {
		return nil, errors.New("owned gateway is missing from the legacy inventory")
	}
	verified := map[string]bool{gateway: true, selected: true}
	var apps []traefik.HTTPApp
	for _, route := range wanted {
		name, netName := docker.ServiceName(route.AppID), orgnet.Name(route.OrgID)
		svc := byName[name]
		nw, err := api.NetworkInspect(ctx, netName, network.InspectOptions{})
		if err != nil || nw.Name != netName || nw.ID == "" || nw.Driver != "overlay" || nw.Scope != "swarm" {
			return nil, errors.New("legacy ingress could not verify the organization overlay")
		}
		app, err := fixedLegacyApp(route, svc, nw.ID, gatewaySpec.TaskTemplate.Networks)
		if err != nil || verified[svc.ID] {
			return nil, errors.Join(errors.New("legacy ingress could not attest the deployed route"), err)
		}
		verified[svc.ID] = true
		apps = append(apps, app)
	}
	for _, svc := range services {
		if svc.ID != gateway && svc.Spec.EndpointSpec != nil && slices.ContainsFunc(svc.Spec.EndpointSpec.Ports, func(port swarm.PortConfig) bool {
			return port.PublishedPort == 80 || port.PublishedPort == 443
		}) {
			return nil, errors.New("an unrelated service publishes a gateway port")
		}
		if !verified[svc.ID] && !sameIngressRouteLabels(svc.Spec.Labels, nil) &&
			!sameIngressRouteLabels(svc.Spec.Labels, map[string]string{"traefik.enable": "false"}) {
			return nil, errors.New("an unrelated Swarm service has routing labels")
		}
	}
	return apps, nil
}

func fixedLegacyApp(route server.IngressLegacyApp, svc swarm.Service, networkID string, gatewayNetworks []swarm.NetworkAttachmentConfig) (traefik.HTTPApp, error) {
	name, netName := docker.ServiceName(route.AppID), orgnet.Name(route.OrgID)
	attached := func(networks []swarm.NetworkAttachmentConfig) bool {
		return slices.ContainsFunc(networks, func(n swarm.NetworkAttachmentConfig) bool { return n.Target == networkID || n.Target == netName })
	}
	replicas := svc.Spec.Mode.Replicated
	if route.Port < 1 || route.Port > 65535 || svc.ID == "" || svc.Spec.Name != name || networkID == "" ||
		replicas == nil || replicas.Replicas == nil || *replicas.Replicas != 1 ||
		!attached(gatewayNetworks) || !attached(svc.Spec.TaskTemplate.Networks) ||
		(svc.Endpoint.Spec.Mode != "" && svc.Endpoint.Spec.Mode != swarm.ResolutionModeVIP) ||
		(svc.Spec.EndpointSpec != nil && svc.Spec.EndpointSpec.Mode == swarm.ResolutionModeDNSRR) ||
		!sameIngressRouteLabels(svc.Spec.Labels, traefik.AppLabels(name, route.Domains, route.Port, netName, nil)) {
		return traefik.HTTPApp{}, errors.New("legacy ingress requires a replicated VIP service with exact applied route labels on its gateway-attached org network")
	}
	app := traefik.HTTPApp{Name: name, ServiceID: svc.ID, NetworkID: networkID, Port: uint16(route.Port), Domains: route.Domains}
	for _, vip := range svc.Endpoint.VirtualIPs {
		if vip.NetworkID == networkID {
			prefix, err := netip.ParsePrefix(vip.Addr)
			if err != nil || !prefix.Addr().Is4() || !prefix.Addr().IsPrivate() || len(app.Backends) != 0 {
				return traefik.HTTPApp{}, errors.New("legacy ingress service has an ambiguous or invalid VIP")
			}
			app.Backends = []traefik.HTTPBackend{{ServiceID: svc.ID, NetworkID: networkID, Port: app.Port, IP: prefix.Addr()}}
		}
	}
	if len(app.Backends) != 1 {
		return traefik.HTTPApp{}, errors.New("legacy ingress service has no VIP on its organization network")
	}
	return app, nil
}

func sameIngressRouteLabels(got, want map[string]string) bool {
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	for k, v := range got {
		if strings.HasPrefix(strings.ToLower(k), "traefik.") {
			if expected, ok := want[k]; !ok || expected != v {
				return false
			}
		}
	}
	return true
}

func ingressImage(ctx context.Context, api *client.Client, image string) ([32]byte, error) {
	var binary [32]byte
	id, ok := strings.CutPrefix(image, "sha256:")
	if _, err := hex.DecodeString(id); !ok || len(id) != 64 || err != nil {
		return binary, errors.New("specify the helper's exact preloaded image ID")
	}
	im, err := api.ImageInspect(ctx, image)
	if err != nil || im.ID != image || im.Os != "linux" || im.Architecture != runtime.GOARCH || im.Config == nil ||
		len(im.Config.Volumes) != 0 || len(im.Config.Env) != 0 {
		return binary, errors.New("helper requires a native local image without inherited environment or volumes")
	}
	f, err := os.Open("/proc/self/exe")
	if err != nil {
		return binary, err
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	if err := errors.Join(err, f.Close()); err != nil {
		return binary, err
	}
	return [32]byte(h.Sum(nil)), nil
}

func verifyIngressImage(ctx context.Context, api *client.Client, image string) (_ [32]byte, retErr error) {
	binary, err := ingressImage(ctx, api, image)
	if err != nil {
		return binary, err
	}
	const executable = "/usr/local/bin/krill"
	probe, err := api.ContainerCreate(ctx, &container.Config{Image: image, Entrypoint: []string{executable}, Cmd: []string{"--version"}}, &container.HostConfig{NetworkMode: "none"}, nil, nil, "")
	if err != nil {
		return binary, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		retErr = errors.Join(retErr, api.ContainerRemove(cleanup, probe.ID, container.RemoveOptions{}))
	}()
	for dir := filepath.Dir(executable); ; dir = filepath.Dir(dir) {
		info, err := api.ContainerStatPath(ctx, probe.ID, dir)
		if err != nil || !info.Mode.IsDir() || info.Mode.Perm()&0001 == 0 {
			return binary, errors.New("helper image executable directories must be traversable by the unprivileged helper")
		}
		if dir == "/" {
			break
		}
	}
	stream, _, err := api.CopyFromContainer(ctx, probe.ID, executable)
	if err != nil {
		return binary, errors.New("helper image does not contain the Krill executable")
	}
	defer stream.Close()
	r := tar.NewReader(stream)
	header, err := r.Next()
	if err != nil || header.Typeflag != tar.TypeReg || header.Mode&0001 == 0 || header.Size <= 0 || header.Size > 128<<20 {
		return binary, errors.New("helper image executable is not a regular native executable")
	}
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil || [32]byte(h.Sum(nil)) != binary {
		return binary, errors.New("helper executable differs from the installed Krill binary")
	}
	return binary, nil
}

func ingressCredentialPaths(id [32]byte) (cert, key string) {
	prefix := filepath.Join("tls", hex.EncodeToString(id[:]))
	return filepath.Join(prefix, "gateway.pem"), filepath.Join(prefix, "gateway.key")
}

func newIngressAppCredential() ([32]byte, error) {
	var zero [32]byte
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return zero, err
	}
	now := time.Now()
	leaf := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Krill ingress gateway"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.AddDate(1, 0, 0), BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
	if err != nil {
		return zero, err
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return zero, err
	}
	id := sha256.Sum256(der)
	cert, keyPath := ingressCredentialPaths(id)
	root := filepath.Join(ingressStateDir, "plugins")
	if err := os.MkdirAll(filepath.Join(root, filepath.Dir(cert)), 0700); err != nil {
		return zero, err
	}
	for _, file := range []struct {
		path, kind string
		data       []byte
	}{{cert, "CERTIFICATE", der}, {keyPath, "PRIVATE KEY", private}} {
		f, err := os.OpenFile(filepath.Join(root, file.path), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return zero, err
		}
		_, err = f.Write(pem.EncodeToMemory(&pem.Block{Type: file.kind, Bytes: file.data}))
		if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
			return zero, err
		}
	}
	for _, dir := range []string{filepath.Dir(cert), "tls", ".", ".."} {
		f, err := os.Open(filepath.Join(root, dir))
		if err != nil {
			return zero, err
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return zero, err
		}
	}
	return id, nil
}

func readIngressCredentialFile(path string) ([]byte, error) {
	path = filepath.Join(ingressStateDir, "plugins", path)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 16<<10 {
		return nil, errors.New("invalid private ingress gateway credential file")
	}
	return os.ReadFile(path)
}

func ingressGatewayClientExpiry(id [32]byte) (time.Time, error) {
	cert, _ := ingressCredentialPaths(id)
	pem, err := readIngressCredentialFile(cert)
	if err != nil {
		return time.Time{}, err
	}
	leaf, err := link.ParseCert(string(pem))
	if err != nil || sha256.Sum256(leaf.Raw) != id {
		return time.Time{}, errors.New("installed ingress gateway credential does not match the sealed identity")
	}
	return leaf.NotAfter, nil
}

func ingressAppCredential(id [32]byte) (leaf, certFile, keyFile string, err error) {
	certFile, keyFile = ingressCredentialPaths(id)
	cert, err := readIngressCredentialFile(certFile)
	if err != nil {
		return "", "", "", err
	}
	key, err := readIngressCredentialFile(keyFile)
	if err != nil {
		return "", "", "", err
	}
	pair, err := tls.X509KeyPair(cert, key)
	now := time.Now()
	if err != nil || sha256.Sum256(pair.Certificate[0]) != id || now.Before(pair.Leaf.NotBefore) || !now.Before(pair.Leaf.NotAfter) {
		return "", "", "", errors.New("installed ingress gateway credential does not match the sealed identity")
	}
	return string(cert), filepath.Join("/plugins-local", certFile), filepath.Join("/plugins-local", keyFile), nil
}

func fixedIngressScope(ctx context.Context, api *client.Client, cfg config.Config, pool *pgxpool.Pool, plan traefik.InstalledIngressPlan, viaRelay bool) (*link.IngressReplicaPreparation, db.Domain, int64, string, error) {
	cluster, node, err := verifySingleIngressManager(ctx, api)
	if err != nil {
		return nil, db.Domain{}, 0, "", err
	}
	prep, err := link.NewIngressReplicaPreparation(link.NewStore(pool), cfg.IngressPrepareHost, cluster, node)
	if err != nil {
		return nil, db.Domain{}, 0, "", err
	}
	domain, org, err := fixedIngressDomain(ctx, pool, plan.Host, viaRelay)
	return prep, domain, org, node, err
}

func installedIngressACME(cfg config.Config) (*traefik.InstalledIngressACME, error) {
	private := cfg.IngressACMEDirectory != "" || cfg.IngressACMECAFile != "" || cfg.IngressACMETestHours != 0
	if cfg.IngressACMELetsEncrypt {
		if private {
			return nil, errors.New("installed ingress Let's Encrypt cannot be combined with private ACME settings")
		}
		if cfg.AcmeStaging {
			return nil, errors.New("installed ingress Let's Encrypt does not support staging")
		}
		return &traefik.InstalledIngressACME{LetsEncrypt: true}, nil
	}
	if !private {
		return nil, nil
	}
	info, err := os.Stat(cfg.IngressACMECAFile)
	if err != nil || !filepath.IsAbs(cfg.IngressACMECAFile) || !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return nil, errors.New("installed ingress ACME requires a local PEM trust bundle")
	}
	roots, err := os.ReadFile(cfg.IngressACMECAFile)
	if err != nil {
		return nil, errors.New("cannot read the installed ingress ACME trust bundle")
	}
	return traefik.NewInstalledIngressACME(cfg.IngressACMEDirectory, roots, cfg.IngressACMETestHours)
}

func inspectFixedIngressPlan(ctx context.Context, api *client.Client, cfg config.Config) (traefik.InstalledIngressPlan, error) {
	plan, err := readLegacyIngressProvider(ctx, api)
	if err != nil {
		return plan, err
	}
	plan.Host = cfg.IngressPrepareHost
	pool, _, _, err := openIngressDB(ctx, cfg, plan)
	if err != nil {
		return plan, err
	}
	defer pool.Close()
	prep, domain, org, node, err := fixedIngressScope(ctx, api, cfg, pool, plan, false)
	if err != nil {
		return plan, err
	}
	b, err := verifyFixedIngressTask(ctx, api, prep, docker.NewIngressWorker(api, nil), domain, org, plan.Baseline)
	if err != nil || b.NodeID != node {
		return plan, errors.Join(errors.New("fixed ingress task is not on the verified manager"), err)
	}
	if !localIngressHost(cfg.AdvertiseAddr) {
		return plan, errors.New("fixed ingress requires a local advertised address")
	}
	binary, err := ingressImage(ctx, api, cfg.IngressHelperImage)
	if err != nil {
		return plan, err
	}
	plan.ACME, err = installedIngressACME(cfg)
	if err != nil {
		return plan, err
	}
	if plan.ACME == nil {
		plan.Leaf, err = observeIngressApp(ctx, plan.Host, nil)
		if err != nil {
			return plan, err
		}
	}
	plan.App = &traefik.InstalledIngressApp{Binding: b, DomainID: domain.ID, Binary: binary, ImageID: cfg.IngressHelperImage, Address: net.JoinHostPort(cfg.AdvertiseAddr, "443")}
	return plan, nil
}

func completeFixedIngressPlan(ctx context.Context, api *client.Client, plan *traefik.InstalledIngressPlan) error {
	binary, err := verifyIngressImage(ctx, api, plan.App.ImageID)
	if err != nil || binary != plan.App.Binary {
		return errors.New("cannot verify installed helper image")
	}
	plan.App.GatewayCert, err = newIngressAppCredential()
	return err
}

func observeIngressApp(ctx context.Context, host string, roots *x509.CertPool) ([32]byte, error) {
	var zero [32]byte
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	transport := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, "127.0.0.1:443")
		}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
	if err != nil {
		return zero, err
	}
	res, err := transport.RoundTrip(req)
	if err != nil {
		return zero, fmt.Errorf("direct HTTPS application probe: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.TLS == nil || len(res.TLS.VerifiedChains) == 0 {
		return zero, errors.New("fixed ingress requires a trusted direct application HTTPS route with GET / returning 200")
	}
	return sha256.Sum256(res.TLS.PeerCertificates[0].Raw), nil
}

func setIngressAppRoute(ctx context.Context, cfg config.Config, plan traefik.InstalledIngressPlan, enabled bool) error {
	pool, _, _, err := openIngressDB(ctx, cfg, plan)
	if err != nil {
		return err
	}
	defer pool.Close()
	if enabled {
		domain, org, err := fixedIngressDomain(ctx, pool, plan.Host, false)
		if err != nil || domain.ID != plan.App.DomainID || org != plan.App.Binding.OrgID {
			return errors.New("fixed ingress route changed before selection")
		}
	}
	return hostshare.NewStore(pool).SetFixedIngress(ctx, plan.Host, plan.App.DomainID, plan.App.Binding.AppID, plan.App.Binding.OrgID, enabled)
}

func serveFixedIngress(ctx, boot context.Context, api *client.Client, cfg config.Config, t *traefik.InstalledIngressTrial, v traefik.InstalledIngressView) error {
	var lock *os.File
	if v.Phase == traefik.InstalledIngressConfirmed {
		var err error
		lock, err = t.LockOperator()
		if err != nil {
			return errors.New("installed ingress operator is busy")
		}
		defer func() {
			if lock != nil {
				_ = lock.Close()
			}
		}()
		current, err := t.View(boot)
		if err != nil || current.Epoch != v.Epoch || current.Phase != v.Phase || current.Plan.App == nil {
			return errors.New("installed ingress changed before startup")
		}
		v = current
	}
	plan, app := v.Plan, v.Plan.App
	if v.Handoff != "" && v.Deploy == nil {
		return errors.New("installed ingress has a legacy unresolved Deploy handoff; gateway ownership retained")
	}
	if cfg.IngressPrepareHost != plan.Host || cfg.IngressHelperImage != app.ImageID || !localIngressHost(cfg.AdvertiseAddr) || v.Draining || v.Phase == traefik.InstalledIngressReturned {
		return errors.New("fixed ingress settings changed or ingress is held for return")
	}
	acme, err := installedIngressACME(cfg)
	if err != nil || (acme == nil) != (plan.ACME == nil) || (acme != nil && *acme != *plan.ACME) {
		return errors.New("installed ingress ACME policy changed; gateway ownership retained")
	}
	binary, err := ingressImage(boot, api, app.ImageID)
	if err != nil || binary != app.Binary {
		return errors.New("installed binary/helper identity changed during ingress ownership")
	}
	pool, tokens, gatewaySecret, err := openIngressDB(boot, cfg, plan)
	if err != nil {
		return err
	}
	defer pool.Close()
	prep, domain, org, node, err := fixedIngressScope(boot, api, cfg, pool, plan, true)
	b := app.Binding
	if err != nil || domain.ID != app.DomainID || domain.ApplicationID != b.AppID || org != b.OrgID || node != b.NodeID {
		return errors.Join(errors.New("fixed ingress cannot restore the sealed application scope"), err)
	}
	worker := docker.NewIngressWorker(api, nil)
	leaf, _, _, err := ingressAppCredential(app.GatewayCert)
	if err != nil {
		return err
	}
	authority, err := link.NewIngressHelperAuthority(leaf)
	if err != nil {
		return err
	}
	if v.Deploy == nil {
		got, err := verifyFixedIngressTask(boot, api, prep, worker, domain, org, plan.Baseline)
		if err != nil || got != b {
			if v.Phase == traefik.InstalledIngressConfirmed && plan.OperationID != "" && v.Rotation == nil && v.Handoff == "" {
				if err := t.FenceUnavailableApp(boot, v.Epoch, plan.OperationID); err != nil {
					return err
				}
				return errIngressTargetUnavailable
			}
			return errors.Join(errors.New("fixed ingress cannot restore the sealed application task"), err)
		}
	}
	pub := t.AppPublisher(v, "", "")
	local, cancel := context.WithCancel(ctx)
	handoff := &fixedIngressHandoff{ctx: local, api: api, pool: pool, trial: t, view: v, publisher: pub,
		prep: prep, worker: worker, authority: authority, credential: app.GatewayCert, slots: make(map[*fixedIngressSlot]struct{})}
	defer func() {
		cancel()
		handoff.close()
		if ctx.Err() != nil {
			shutdown, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			if err := t.CloseAppAdmission(shutdown, v.Epoch); err != nil {
				slog.Error("record clean installed ingress shutdown", "err", err)
			}
		}
	}()
	if v.Deploy == nil {
		if v.Rotation != nil {
			if err := handoff.recoverGatewayRotation(boot); err != nil {
				return err
			}
		} else if lock != nil {
			if err := awaitIngress(boot, func(ctx context.Context) error { return worker.ReapDetached(ctx, app.ImageID, b) }); err != nil {
				return err
			}
		}
		initial, err := handoff.openSlot(boot, b)
		if err != nil {
			return err
		}
		if err := handoff.selectTarget("active", initial); err != nil {
			return err
		}
	} else {
		if lock == nil {
			return errors.New("installed ingress deploy recovery requires the operator lock")
		}
		if _, err := handoff.inspectHandoff(boot, v, *v.Deploy); err != nil {
			return err
		}
	}
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	defer ln.Close()
	ingressClient := &link.IngressClientConfig{Host: plan.Host,
		Observe: func(ctx context.Context, addr, host string) (string, string, error) {
			return t.ObserveApp(ctx, v.Epoch, addr, host, pub, handoff.steadyHelper)
		},
		BeforeOpen: func(ctx context.Context, task, generation string) error {
			return t.OpenAppAdmission(ctx, v.Epoch, task, generation, pub)
		},
		ObserveDrain: func(ctx context.Context, addr, host string) (string, string, error) {
			return t.ObserveAppDrain(ctx, v.Epoch, addr, host, pub)
		},
	}
	if plan.ACME != nil {
		ingressClient.ValidateACME = func(ctx context.Context, addr, host string) (string, error) {
			return t.ValidateAppACME(ctx, v.Epoch, addr, host)
		}
	}
	linkSvc := link.NewService(pool, hostshare.NewStore(pool), link.Config{
		AdvertiseAddr: cfg.AdvertiseAddr, ListenAddr: cfg.ListenAddr, LinkListenAddr: cfg.LinkListenAddr, Version: buildinfo.Version,
		IngressClient: ingressClient,
	})
	engine := docker.EngineForClient(api)
	if ov, ok := engine.(docker.OverlayNetworks); ok {
		ov.SetOverlayMTU(cfg.OverlayMTU)
	}
	egress, err := link.NewEgress(linkSvc, engine, gatewaySecret)
	if err != nil {
		linkSvc.Close()
		return err
	}
	if err := linkSvc.Start(boot); err != nil {
		linkSvc.Close()
		return err
	}
	egressDone := make(chan struct{})
	go func() { defer close(egressDone); egress.Run() }()
	admission := make(chan struct{})
	go func() {
		defer close(admission)
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for local.Err() == nil {
			handoff.mu.Lock()
			ready := handoff.active != nil && time.Now().Before(handoff.active.until)
			handoff.mu.Unlock()
			v, err := t.View(local)
			if err == nil && v.Phase == traefik.InstalledIngressConfirmed && !v.Draining {
				if v.Rotation != nil {
					if err := handoff.rotateGateway(v); err != nil && local.Err() == nil {
						slog.Warn("installed gateway client rotation needs recovery", "err", err)
					}
				} else if ready {
					_ = linkSvc.ConfirmIngress(local)
				} else if v.Handoff == "" {
					if err := handoff.reopenExpiredSlot(); err != nil && local.Err() == nil {
						slog.Warn("fixed ingress helper recovery not ready", "err", err)
					}
				}
			}
			select {
			case <-local.Done():
			case <-tick.C:
			}
		}
	}()
	defer func() { cancel(); <-admission; linkSvc.Close(); <-egressDone }()
	var deployAPI *krillapi.Service
	if cfg.AgentAPIEnabled {
		deployAPI = krillapi.NewService(db.New(pool), engine, nil)
		deployAPI.SetStopping(local)
		deployAPI.SetIngressDeploy(handoff.enqueue)
		controller := &ingressController{cfg: cfg, pool: pool, link: linkSvc, trial: t, steady: handoff.steadyHelper}
		deployAPI.SetIngressLifecycle(controller.command)
	}
	upstream, err := url.Parse(plan.LegacyURL)
	if err != nil {
		return errors.New("sealed panel provider URL is invalid")
	}
	upstream.Path = ""
	// A server-wide write deadline would cut off bounded API waits and MCP streams.
	srv := &http.Server{Handler: server.InstalledIngressHTTP(pool, pub, &server.ClientIngressBackends{
		Fixed: &b, Host: plan.Host, DomainID: domain.ID, PanelUpstream: upstream.String(),
		Config: cfg, Engine: engine, Link: linkSvc, Trial: t,
		ResolveLegacy: func(ctx context.Context, routes []server.IngressLegacyApp) ([]traefik.HTTPApp, error) {
			return fixedLegacyApps(ctx, api, plan.Baseline.Service, b.ServiceID, routes)
		},
	}, tokens, deployAPI), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	stop := context.AfterFunc(local, func() { _ = srv.Close() })
	defer stop()
	if v.Deploy != nil {
		owner := lock
		lock = nil
		handoff.jobs.Add(1)
		go func() {
			defer handoff.jobs.Done()
			defer owner.Close()
			slog.Info("resuming installed ingress deploy", "deployment", v.Deploy.ID, "phase", v.Deploy.Phase)
			handoff.runDeploy(v, *v.Deploy, nil)
		}()
	} else if lock != nil {
		_ = lock.Close()
		lock = nil
	}
	slog.Info("installed fixed ingress publisher starting", "phase", v.Phase, "app_task", b.TaskID)
	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func reserveIngressRelay(ctx context.Context, api *client.Client, host, peer string) error {
	cfg, err := config.Load()
	if err != nil || !cfg.IngressRelay {
		return errors.New("load the installed relay configuration with KRILL_LINK_INGRESS_RELAY enabled")
	}
	plan, err := readLegacyIngressProvider(ctx, api)
	if err != nil {
		return err
	}
	pool, _, _, err := openIngressDB(ctx, cfg, plan)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := hostshare.NewStore(pool).ReplaceIngressHosts(ctx, []hostshare.IngressHost{{Host: host, Peer: peer}}); err != nil {
		return err
	}
	fmt.Println("relay ingress reservation saved")
	return nil
}

func stopIngressApp(ctx context.Context, api *client.Client, app traefik.InstalledIngressApp) error {
	if err := stopIngressUnit(ctx, false); err != nil {
		return err
	}
	_, node, err := verifySingleIngressManager(ctx, api)
	if err != nil || node != app.Binding.NodeID {
		return errors.Join(traefik.ErrInstalledIngressNotQuiesced, err)
	}
	worker := docker.NewIngressWorker(api, nil)
	return awaitIngress(ctx, func(ctx context.Context) error {
		return worker.ReapDetached(ctx, app.ImageID, app.Binding)
	})
}
