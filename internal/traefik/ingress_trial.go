package traefik

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"
	"golang.org/x/sys/unix"

	"github.com/proshik/krill/internal/docker"
)

const (
	ingressTrialPrepared  = "prepared"
	ingressTrialArmed     = "armed"
	ingressTrialPending   = "pending"
	ingressTrialConfirmed = "confirmed"
	ingressTrialReturning = "returning"
	ingressTrialReturned  = "returned"
	trialUpdateBudget     = 5 * time.Second
	trialACMEVolume       = "krill-traefik-acme"
)

var (
	errTrialEpoch    = errors.New("ingress trial epoch is not current")
	errTrialUnarmed  = errors.New("ingress trial has no live independent recovery actor")
	errTrialChanged  = errors.New("ingress trial gateway or storage changed")
	errTrialPhase    = errors.New("ingress trial is not in the required phase")
	errTrialWriting  = errors.New("versioned ingress gateway write was not acknowledged; recovery intent remains")
	errTrialSettling = errors.New("ingress trial return has not settled")
)

type ingressTrialRecord struct {
	Epoch, Phase              string
	Cluster, Node, Volume     string
	Service, OldTask, Address string
	Version                   uint64
	Deadline                  time.Time
	Legacy, Candidate         swarm.ServiceSpec
	Installed                 *installedIngressIntent `json:",omitempty"`
}

func (r ingressTrialRecord) returnDue(epoch string, now time.Time) bool {
	return r.Epoch == epoch && (r.Phase == ingressTrialReturning ||
		(r.Phase == ingressTrialPending && !now.Before(r.Deadline)))
}

func ingressTrialSpec(legacy swarm.ServiceSpec, epoch, node, plugins string) (swarm.ServiceSpec, error) {
	cs := legacy.TaskTemplate.ContainerSpec
	if _, owned := legacy.Labels[docker.IngressGatewayEpochLabel]; owned || legacy.Name != ServiceName || cs == nil ||
		!filepath.IsAbs(plugins) || plugins == "/" || node == "" || epoch == "" || legacy.TaskTemplate.ForceUpdate > math.MaxUint64-2 ||
		legacy.UpdateConfig == nil || legacy.TaskTemplate.Placement == nil || len(cs.Command)+len(cs.Env)+len(cs.Configs)+len(cs.Secrets) != 0 {
		return swarm.ServiceSpec{}, errors.New("unsupported ingress trial baseline")
	}
	if !legacyIngressContainer(cs) {
		return swarm.ServiceSpec{}, errors.New("ingress trial requires the stock gateway image and mounts")
	}
	volume := mount.Mount{Type: mount.TypeVolume, Source: trialACMEVolume, Target: "/letsencrypt"}
	candidate := legacy
	candidate.Labels = maps.Clone(legacy.Labels)
	if candidate.Labels == nil {
		candidate.Labels = make(map[string]string)
	}
	delete(candidate.Labels, specHashLabel)
	candidate.Labels[docker.IngressGatewayEpochLabel] = epoch
	var args []string
	var endpoint, token bool
	for _, arg := range cs.Args {
		switch {
		case arg == "--providers.swarm.endpoint=unix:///var/run/docker.sock", arg == "--providers.swarm.exposedByDefault=false", strings.HasPrefix(arg, "--providers.swarm.network="):
			continue
		case strings.HasPrefix(arg, "--providers.http.endpoint=") && !endpoint:
			endpoint = true
		case strings.HasPrefix(arg, "--providers.http.headers.X-Krill-Gateway-Provider=") && !token:
			token = len(arg) > len("--providers.http.headers.X-Krill-Gateway-Provider=")
		case strings.HasPrefix(arg, ingressProviderPoll),
			arg == "--entrypoints.web.address=:80", arg == "--entrypoints.websecure.address=:443",
			strings.HasPrefix(arg, "--certificatesresolvers.le.acme.email="),
			arg == "--certificatesresolvers.le.acme.storage=/letsencrypt/acme.json",
			arg == "--certificatesresolvers.le.acme.httpchallenge=true", arg == "--certificatesresolvers.le.acme.httpchallenge.entrypoint=web",
			arg == "--certificatesresolvers.le.acme.caserver="+acmeStagingDirectory,
			slices.Contains(gatewayTimeoutArgs, arg), slices.Contains(accessLogArgs(AccessLogFiltered), arg):
		default:
			return swarm.ServiceSpec{}, errors.New("ingress trial found an unsupported gateway option")
		}
		args = append(args, arg)
	}
	if !endpoint || !token {
		return swarm.ServiceSpec{}, errors.New("ingress trial needs an authenticated HTTP provider")
	}
	containerSpec := *cs
	containerSpec.Args = append(args, ingressPluginArg)
	containerSpec.Mounts = []mount.Mount{volume, {Type: mount.TypeBind, Source: plugins, Target: "/plugins-local", ReadOnly: true}}
	candidate.TaskTemplate.ContainerSpec = &containerSpec
	candidate.TaskTemplate.ForceUpdate++
	placement := *legacy.TaskTemplate.Placement
	placement.Constraints = append(slices.Clone(placement.Constraints), "node.id=="+node)
	candidate.TaskTemplate.Placement = &placement
	update := *legacy.UpdateConfig
	update.Order = swarm.UpdateOrderStopFirst
	update.FailureAction = swarm.UpdateFailureActionPause
	candidate.UpdateConfig = &update
	return candidate, nil
}

// This core does not enable Link admission. Its recovery actor and controller
// must share a private, persistent directory on the same manager.
type ingressGatewayInspector struct {
	api *client.Client
}

type ingressGatewayTrial struct {
	ingressGatewayInspector
	dir string
	key cipher.AEAD
}

func openIngressGatewayTrial(api *client.Client, dir string, key [32]byte) (*ingressGatewayTrial, error) {
	info, err := os.Lstat(dir)
	if err != nil || !filepath.IsAbs(dir) || !info.IsDir() || info.Mode().Perm() != 0o700 || key == [32]byte{} || api == nil {
		return nil, errors.New("ingress trial needs a private journal directory and key")
	}
	seal, err := ingressTrialCipher(key)
	if err != nil {
		return nil, err
	}
	return &ingressGatewayTrial{ingressGatewayInspector: ingressGatewayInspector{api: api}, dir: dir, key: seal}, nil
}

func ingressTrialCipher(key [32]byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func readIngressTrialRecord(dir string, key cipher.AEAD) (r ingressTrialRecord, err error) {
	sealed, err := os.ReadFile(filepath.Join(dir, "trial"))
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	return decodeIngressTrialRecord(sealed, key)
}

func decodeIngressTrialRecord(sealed []byte, key cipher.AEAD) (r ingressTrialRecord, err error) {
	plain, err := key.Open(nil, nil, sealed, []byte("krill-ingress-trial-v1"))
	if err != nil || json.Unmarshal(plain, &r) != nil || r.Epoch == "" {
		return ingressTrialRecord{}, errors.New("cannot authenticate ingress trial journal")
	}
	return r, nil
}

func (g *ingressGatewayTrial) lock(name string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(g.dir, name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func (g *ingressGatewayTrial) txn(ctx context.Context, fn func(context.Context, *ingressTrialRecord) error) error {
	ctx, cancel := context.WithTimeout(ctx, trialUpdateBudget)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		lock, err := g.lock("transition.lock")
		if err == nil {
			defer lock.Close()
			r, err := readIngressTrialRecord(g.dir, g.key)
			if err != nil {
				return err
			}
			return fn(ctx, &r)
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (g *ingressGatewayTrial) save(r *ingressTrialRecord) error {
	plain, err := json.Marshal(r)
	if err != nil {
		return errors.New("cannot encode ingress trial journal")
	}
	f, err := os.CreateTemp(g.dir, ".trial-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(g.key.Seal(nil, nil, plain, []byte("krill-ingress-trial-v1")))
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(g.dir, "trial")); err != nil {
		return err
	}
	dir, err := os.Open(g.dir)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func trialPorts(ports []swarm.PortConfig) bool {
	if len(ports) != 2 {
		return false
	}
	for _, port := range []uint32{80, 443} {
		if !slices.Contains(ports, swarm.PortConfig{Protocol: swarm.PortConfigProtocolTCP, TargetPort: port, PublishedPort: port, PublishMode: swarm.PortConfigPublishModeHost}) {
			return false
		}
	}
	return true
}

func (g ingressGatewayInspector) gateway(ctx context.Context, id string) (swarm.Service, string, string, string, error) {
	info, err := g.api.Info(ctx)
	if err != nil || !info.Swarm.ControlAvailable || info.Swarm.Managers != 1 || info.Swarm.NodeID == "" || info.Swarm.Cluster == nil || info.Swarm.Cluster.ID == "" {
		return swarm.Service{}, "", "", "", errors.New("ingress trial requires the sole local Swarm manager")
	}
	s, _, err := g.api.ServiceInspectWithRaw(ctx, id, swarm.ServiceInspectOptions{})
	if err != nil || s.ID == "" || s.Spec.Name != ServiceName || (id != ServiceName && id != s.ID) || s.Spec.EndpointSpec == nil ||
		!trialPorts(s.Spec.EndpointSpec.Ports) || s.Spec.Mode.Replicated == nil || s.Spec.Mode.Replicated.Replicas == nil || *s.Spec.Mode.Replicated.Replicas != 1 {
		return swarm.Service{}, "", "", "", errTrialChanged
	}
	v, err := g.api.VolumeInspect(ctx, trialACMEVolume)
	if err != nil || v.Name != trialACMEVolume || v.Driver != "local" || v.Scope != "local" || v.CreatedAt == "" || v.Mountpoint == "" || len(v.Options) != 0 {
		return swarm.Service{}, "", "", "", errors.New("ingress trial cannot identify the local ACME volume")
	}
	return s, info.Swarm.Cluster.ID, info.Swarm.NodeID, v.CreatedAt + "|" + v.Mountpoint, nil
}

func (g *ingressGatewayTrial) current(ctx context.Context, r *ingressTrialRecord) (swarm.Service, error) {
	s, cluster, node, volume, err := g.gateway(ctx, r.Service)
	if err != nil {
		return swarm.Service{}, err
	}
	if cluster != r.Cluster || node != r.Node || volume != r.Volume {
		return swarm.Service{}, errTrialChanged
	}
	return s, nil
}

func (g ingressGatewayInspector) serving(ctx context.Context, s swarm.Service, node, addr string) (string, error) {
	if s.UpdateStatus != nil && !docker.UpdateSettled(string(s.UpdateStatus.State)) {
		return "", errors.New("ingress trial gateway is not settled")
	}
	ip, port, err := net.SplitHostPort(addr)
	if err != nil || port != "443" || !localIngressIP(ip) {
		return "", errors.New("ingress trial needs a local :443 address")
	}
	tasks, err := g.api.TaskList(ctx, swarm.TaskListOptions{Filters: filters.NewArgs(filters.Arg("service", s.ID), filters.Arg("desired-state", "running"))})
	if err != nil || len(tasks) != 1 {
		return "", errors.New("ingress trial needs exactly one running gateway task")
	}
	task := tasks[0]
	if task.NodeID != node || task.ServiceID != s.ID || task.Status.State != swarm.TaskStateRunning || task.Status.ContainerStatus == nil ||
		task.Spec.ForceUpdate != s.Spec.TaskTemplate.ForceUpdate || !reflect.DeepEqual(task.Spec.ContainerSpec, s.Spec.TaskTemplate.ContainerSpec) {
		return "", errors.New("ingress trial gateway task does not implement the exact spec")
	}
	cs := s.Spec.TaskTemplate.ContainerSpec
	box, err := g.api.ContainerInspect(ctx, task.Status.ContainerStatus.ContainerID)
	if err != nil || box.State == nil || !box.State.Running || box.Config == nil || box.Config.Labels["com.docker.swarm.task.id"] != task.ID ||
		!slices.Equal(box.Config.Cmd, cs.Args) || slices.ContainsFunc(box.Config.Env, func(v string) bool { return strings.HasPrefix(v, "TRAEFIK_") }) ||
		box.NetworkSettings == nil || len(box.Mounts) != len(cs.Mounts) {
		return "", errors.New("ingress trial could not verify the serving gateway container")
	}
	for _, want := range cs.Mounts {
		if !slices.ContainsFunc(box.Mounts, func(got container.MountPoint) bool {
			source := got.Source
			if got.Type == mount.TypeVolume {
				source = got.Name
			}
			return got.Type == want.Type && source == want.Source && got.Destination == want.Target && got.RW != want.ReadOnly
		}) {
			return "", errors.New("ingress trial gateway mounts differ from its spec")
		}
	}
	for _, port := range []string{"80", "443"} {
		found := false
		for key, bindings := range box.NetworkSettings.Ports {
			if string(key) != port+"/tcp" {
				continue
			}
			for _, p := range bindings {
				found = found || (p.HostPort == port && publishesIngressIP(p.HostIP, ip))
			}
		}
		if !found {
			return "", errors.New("ingress trial task does not publish both ports on the expected address")
		}
	}
	return task.ID, nil
}

func (g *ingressGatewayTrial) prepare(ctx context.Context, addr, plugins, endpoint string, window time.Duration) (string, error) {
	return g.prepareWithIntent(ctx, addr, plugins, endpoint, window, nil)
}

func (g *ingressGatewayTrial) prepareWithIntent(ctx context.Context, addr, plugins, endpoint string, window time.Duration, intent *installedIngressIntent) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || window <= trialUpdateBudget {
		return "", errors.New("invalid ingress trial endpoint or window")
	}
	epoch := rand.Text()
	err = g.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		if r.Epoch != "" && (r.Phase != ingressTrialReturned || (r.Installed != nil && !r.Installed.Released)) {
			return errTrialPhase
		}
		s, cluster, node, volume, err := g.gateway(ctx, ServiceName)
		if err != nil {
			return err
		}
		candidate, err := ingressTrialSpec(s.Spec, epoch, node, plugins)
		if err != nil {
			return err
		}
		if s.Spec.UpdateConfig.Order != swarm.UpdateOrderStopFirst || !slices.Equal(s.Spec.TaskTemplate.Placement.Constraints, []string{"node.role==manager"}) {
			return errors.New("ingress trial cannot restore a legacy placement that is not stock StopFirst")
		}
		task, err := g.serving(ctx, s, node, addr)
		if err != nil {
			return err
		}
		if intent != nil && intent.Baseline != (LegacyIngressGateway{Service: s.ID, Task: task, Version: s.Version.Index}) {
			return errTrialChanged
		}
		for i, arg := range candidate.TaskTemplate.ContainerSpec.Args {
			if strings.HasPrefix(arg, "--providers.http.endpoint=") {
				candidate.TaskTemplate.ContainerSpec.Args[i] = "--providers.http.endpoint=" + endpoint
			}
		}
		if intent != nil && intent.App != nil {
			candidate.TaskTemplate.ContainerSpec.Args = installedAppGatewayArgs(candidate.TaskTemplate.ContainerSpec.Args, intent.ACME)
		}
		return g.save(&ingressTrialRecord{Epoch: epoch, Phase: ingressTrialPrepared, Cluster: cluster, Node: node, Volume: volume, Service: s.ID,
			OldTask: task, Address: addr, Version: s.Version.Index, Deadline: time.Now().Add(window), Legacy: s.Spec, Candidate: candidate, Installed: intent})
	})
	if err != nil {
		return "", err
	}
	return epoch, nil
}

func installedAppGatewayArgs(args []string, acme *InstalledIngressACME) []string {
	args = slices.DeleteFunc(args, func(arg string) bool { return strings.HasPrefix(arg, ingressProviderPoll) })
	args = append(args, ingressProviderReadyPollArg)
	if acme == nil {
		return args
	}
	var email string
	for _, arg := range args {
		if value, ok := strings.CutPrefix(arg, "--certificatesresolvers.le.acme.email="); ok {
			email = value
			break
		}
	}
	return append(args, acme.resolverArgs(email)...)
}

func (g *ingressGatewayTrial) lockRecovery(epoch string) (*os.File, error) {
	return g.lock(fmt.Sprintf("actor-%x.lock", sha256.Sum256([]byte(epoch))))
}

func (g *ingressGatewayTrial) checkActor(epoch string) error {
	lock, err := g.lockRecovery(epoch)
	if err == nil {
		_ = lock.Close()
		return errTrialUnarmed
	}
	if !errors.Is(err, unix.EWOULDBLOCK) {
		return err
	}
	return nil
}

func (g *ingressGatewayTrial) apply(ctx context.Context, epoch string, preflight func(context.Context) error) error {
	if preflight == nil {
		return errors.New("ingress trial preflight is required")
	}
	if err := preflight(ctx); err != nil {
		return err
	}
	return g.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		if r.Epoch != epoch || epoch == "" {
			return errTrialEpoch
		}
		if r.Phase != ingressTrialArmed || time.Until(r.Deadline) <= trialUpdateBudget || (r.Installed != nil && r.Installed.Draining) {
			return errTrialUnarmed
		}
		s, err := g.current(ctx, r)
		if err != nil || s.Version.Index != r.Version || !reflect.DeepEqual(s.Spec, r.Legacy) {
			return errTrialChanged
		}
		task, err := g.serving(ctx, s, r.Node, r.Address)
		if err != nil || task != r.OldTask {
			return errTrialChanged
		}
		if err := g.checkActor(epoch); err != nil {
			return err
		}
		if time.Until(r.Deadline) <= trialUpdateBudget {
			return errTrialUnarmed
		}
		r.Phase = ingressTrialPending
		if err := g.save(r); err != nil {
			return err
		}
		if err := g.checkActor(epoch); err != nil {
			return err
		}
		return g.write(ctx, s, r.Candidate)
	})
}

func (g *ingressGatewayTrial) write(ctx context.Context, s swarm.Service, spec swarm.ServiceSpec) error {
	if _, err := g.api.ServiceUpdate(ctx, s.ID, s.Version, spec, swarm.ServiceUpdateOptions{}); err != nil {
		return errTrialWriting
	}
	return nil
}

func (g *ingressGatewayTrial) candidate(ctx context.Context, r *ingressTrialRecord) (string, error) {
	s, err := g.current(ctx, r)
	if err != nil || !reflect.DeepEqual(s.Spec, r.Candidate) || s.Version.Index <= r.Version {
		return "", errTrialChanged
	}
	task, err := g.serving(ctx, s, r.Node, r.Address)
	if err != nil || task == r.OldTask {
		return "", errors.New("ingress trial candidate task is not serving")
	}
	return task, nil
}

// IngressCommit keeps the caller's authority locked across the durable decision.
type IngressCommit func(context.Context, func() error) error

func (g *ingressGatewayTrial) confirm(ctx context.Context, epoch, generation string, publisher *IngressPublisher, roots *x509.CertPool, commit IngressCommit, direct func(context.Context) error) error {
	if publisher == nil || generation == "" || direct == nil {
		return errors.New("ingress trial confirmation needs generation and direct route evidence")
	}
	var address, witness string
	pending := func(r *ingressTrialRecord) error {
		if r.Epoch != epoch || epoch == "" {
			return errTrialEpoch
		}
		if r.Phase != ingressTrialPending || !time.Now().Before(r.Deadline) || (r.Installed != nil && r.Installed.Draining) {
			return errTrialPhase
		}
		return g.checkActor(epoch)
	}
	if err := g.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) (err error) {
		if err := pending(r); err != nil {
			return err
		}
		address = r.Address
		witness, err = g.candidate(ctx, r)
		return err
	}); err != nil {
		return err
	}
	if err := direct(ctx); err != nil {
		return err
	}
	return g.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		if err := pending(r); err != nil {
			return err
		}
		var leaf [32]byte
		if r.Installed != nil && r.Installed.App != nil {
			leaf = r.Installed.Leaf
		}
		witnessPublisher := *publisher
		if err := witnessPublisher.bindPublicACME(r); err != nil {
			return err
		}
		gen, err := witnessPublisher.probePinned(ctx, address, roots, leaf)
		if err != nil || gen != generation {
			return errors.New("ingress trial did not prove the expected protected generation")
		}
		after, err := g.candidate(ctx, r)
		if err != nil || after != witness || !time.Now().Before(r.Deadline) {
			return errTrialChanged
		}
		save := func() error {
			if err := pending(r); err != nil {
				return err
			}
			r.Phase = ingressTrialConfirmed
			return g.save(r)
		}
		if commit != nil {
			return commit(ctx, save)
		}
		if r.Installed != nil && r.Installed.OperationID != "" {
			return errTrialPhase
		}
		return save()
	})
}

var ErrInstalledIngressNotQuiesced = errors.New("installed ingress owner and helpers are not quiescent; guard retained")

func (g *ingressGatewayTrial) restore(ctx context.Context, r *ingressTrialRecord) error {
	if i := r.Installed; i != nil && i.App != nil && !i.Quiesced {
		return ErrInstalledIngressNotQuiesced
	}
	s, err := g.current(ctx, r)
	if err != nil {
		return err
	}
	legacy := r.Legacy
	legacy.TaskTemplate.ForceUpdate += 2
	staged := legacy
	staged.Labels = maps.Clone(legacy.Labels)
	if staged.Labels == nil {
		staged.Labels = make(map[string]string)
	}
	delete(staged.Labels, specHashLabel)
	staged.Labels[docker.IngressGatewayEpochLabel] = r.Epoch
	update := *legacy.UpdateConfig
	update.FailureAction = swarm.UpdateFailureActionPause
	staged.UpdateConfig = &update
	isStaged, isFinal := reflect.DeepEqual(s.Spec, staged), reflect.DeepEqual(s.Spec, legacy)
	if !isStaged && !isFinal && !reflect.DeepEqual(s.Spec, r.Legacy) && !reflect.DeepEqual(s.Spec, r.Candidate) {
		return errTrialChanged
	}
	if r.Phase != ingressTrialReturning {
		r.Phase = ingressTrialReturning
		if err := g.save(r); err != nil {
			return err
		}
	}
	// Fence a lost apply even when legacy is still visible. Pause rather than
	// rolling a failed return back onto the candidate.
	if !isStaged && !isFinal {
		if err := g.write(ctx, s, staged); err != nil {
			return err
		}
		return errTrialSettling
	}
	if s.Version.Index <= r.Version {
		return errTrialChanged
	}
	if isStaged {
		if _, err := g.serving(ctx, s, r.Node, r.Address); err != nil {
			return errTrialSettling
		}
		if err := g.write(ctx, s, legacy); err != nil {
			return err
		}
		s, err = g.current(ctx, r)
		if err != nil || !reflect.DeepEqual(s.Spec, legacy) {
			return errTrialChanged
		}
	}
	r.Phase = ingressTrialReturned
	return g.save(r)
}

func trialContinue(ctx context.Context, err error) (bool, error) {
	if err != nil && !errors.Is(err, errTrialSettling) && !errors.Is(err, errTrialWriting) {
		return false, err
	}
	select {
	case <-ctx.Done():
		return false, errors.Join(err, ctx.Err())
	case <-time.After(150 * time.Millisecond):
		return true, nil
	}
}

func (g *ingressGatewayTrial) returnTrial(ctx context.Context, epoch string) error {
	ctx, cancel := context.WithTimeout(ctx, convergeTimeout)
	defer cancel()
	for {
		err := g.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
			if r.Epoch != epoch || epoch == "" {
				return errTrialEpoch
			}
			switch r.Phase {
			case ingressTrialPending, ingressTrialConfirmed, ingressTrialReturning:
				return g.restore(ctx, r)
			case ingressTrialPrepared, ingressTrialArmed:
				r.Phase = ingressTrialReturned
				return g.save(r)
			case ingressTrialReturned:
				return nil
			default:
				return errTrialPhase
			}
		})
		if err == nil {
			return nil
		}
		if again, err := trialContinue(ctx, err); !again {
			return err
		}
	}
}

func (g *ingressGatewayTrial) watch(ctx context.Context, epoch string) error {
	var lock *os.File
	defer func() {
		if lock != nil {
			_ = lock.Close()
		}
	}()
	for {
		done := false
		err := g.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
			if r.Epoch != epoch || epoch == "" {
				return errTrialEpoch
			}
			switch r.Phase {
			case ingressTrialConfirmed, ingressTrialReturned:
				done = true
				return nil
			case ingressTrialPrepared, ingressTrialArmed:
				if !time.Now().Before(r.Deadline) {
					done = true
					return nil
				}
			case ingressTrialPending, ingressTrialReturning:
			default:
				return errTrialPhase
			}
			if lock == nil {
				s, err := g.current(ctx, r)
				if err != nil {
					return err
				}
				if (r.Phase == ingressTrialPrepared || r.Phase == ingressTrialArmed) &&
					(s.Version.Index != r.Version || !reflect.DeepEqual(s.Spec, r.Legacy)) {
					return errTrialChanged
				}
				// A restarting actor must authenticate the journal and manager
				// before its lock can satisfy the controller's liveness check.
				lock, err = g.lockRecovery(epoch)
				if err != nil {
					return fmt.Errorf("cannot claim independent ingress recovery: %w", err)
				}
			}
			if r.returnDue(epoch, time.Now()) {
				err := g.restore(ctx, r)
				done = err == nil
				return err
			}
			if r.Phase == ingressTrialPrepared {
				r.Phase = ingressTrialArmed
				return g.save(r)
			}
			return nil
		})
		if done {
			return err
		}
		if again, err := trialContinue(ctx, err); !again {
			return err
		}
	}
}
