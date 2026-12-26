package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/docker/docker/client"

	"github.com/proshik/krill/internal/config"
	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/selfupdate"
	"github.com/proshik/krill/internal/traefik"
)

func runIngress(args []string) int {
	if len(args) != 1 && !(len(args) == 3 && args[0] == "reserve") {
		fmt.Fprintln(os.Stderr, "usage: krill ingress start|status|confirm|return|rotate-gateway-client; krill ingress reserve HOST PEER")
		return 2
	}
	verb := args[0]
	switch verb {
	case "reserve":
		if len(args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: krill ingress reserve HOST PEER")
			return 2
		}
	case "start", "status", "confirm", "return", "rotate-gateway-client":
	default:
		fmt.Fprintln(os.Stderr, "usage: krill ingress start|status|confirm|return|rotate-gateway-client; krill ingress reserve HOST PEER")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	limit := 5 * time.Second
	if verb == "start" || verb == "return" || verb == "rotate-gateway-client" {
		limit = 65 * time.Second
	} else if verb == "confirm" || verb == "reserve" {
		limit = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if verb == "reserve" {
		if runtime.GOOS != "linux" || os.Geteuid() != 0 {
			fmt.Fprintln(os.Stderr, "relay ingress reservation requires a local Linux root operator")
			return 3
		}
	} else if !installedIngressHost(ctx) || inIngressUnit(ingressUnit) || inIngressUnit(ingressRecoveryUnit) {
		fmt.Fprintln(os.Stderr, "ingress requires a root-operated Linux/systemd host installation and an operator outside its units")
		return 3
	}
	secret.Init(os.Getenv("KRILL_SECRET_KEY"))
	if err := operateIngress(ctx, verb, args[1:]...); err != nil {
		fmt.Fprintf(os.Stderr, "ingress %s: %v\n", verb, err)
		return 3
	}
	return 0
}

func operateIngress(ctx context.Context, verb string, args ...string) error {
	api, err := localIngressDocker()
	if err != nil {
		return err
	}
	defer api.Close()
	if verb == "status" {
		return ingressStatus(ctx, api)
	}
	if verb == "reserve" {
		return reserveIngressRelay(ctx, api, args[0], args[1])
	}
	reservation, err := selfupdate.ReserveHostUpdates()
	if err != nil {
		return err
	}
	defer reservation.Close()
	if err := checkIngressUpdateActors(ctx); err != nil {
		return err
	}
	if verb == "start" {
		if err := verifyRecoveryUnit(ctx); err != nil {
			return err
		}
		if err := verifyIngressProcess(ctx); err != nil {
			return err
		}
	}
	trial, err := traefik.OpenInstalledIngressTrial(api, ingressStateDir, verb == "start")
	if errors.Is(err, os.ErrNotExist) && verb == "confirm" {
		return errors.New("confirmation requires a pending fixed application trial")
	}
	if err != nil {
		return err
	}
	if verb == "rotate-gateway-client" {
		if cfg, configErr := config.Load(); configErr == nil {
			trial.SetReturnFence(installedOperations(cfg).returnHeld)
		}
		return rotateInstalledGatewayClient(ctx, trial)
	}
	lock, err := trial.LockOperator()
	if err != nil {
		return errors.New("installed ingress operator transition is busy or unknown")
	}
	defer lock.Close()
	view, err := trial.View(ctx)
	if err != nil {
		return err
	}
	if verb == "confirm" {
		if view.Plan.OperationID != "" {
			return errors.New("use the bound API operation to confirm this trial")
		}
		return confirmInstalledApp(ctx, trial, view, nil)
	}
	if verb == "return" {
		if view.Rotation != nil {
			return errors.New("gateway client rotation is pending; wait for recovery before return")
		}
		returnErr := returnInstalledIngress(ctx, api, trial, view)
		if view.Plan.OperationID != "" {
			// A damaged receipt must never prevent the local emergency return.
			verify, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer done()
			current, readErr := trial.View(verify)
			cfg, cfgErr := config.Load()
			if readErr != nil || cfgErr != nil || current.Epoch != view.Epoch || current.Released && installedOperations(cfg).rememberRelease(verify, cfg, current) != nil {
				fmt.Fprintln(os.Stderr, "could not record local release in ingress history; keep the trial journal")
			}
		}
		return returnErr
	}
	if view.Epoch != "" && !view.Released {
		return errors.New("an installed ingress intent already owns the gateway; use status or return")
	}
	writer, err := gatewayStartLock(ctx, gatewayLockPath, ingressStateDir)
	if err != nil {
		return err
	}
	defer writer.Close()
	if view.Plan.OperationID != "" {
		cfg, err := config.Load()
		if err != nil || installedOperations(cfg).rememberRelease(ctx, cfg, view) != nil {
			return errors.New("cannot replace the released API journal before recording its release")
		}
	}
	host := os.Getenv("KRILL_LINK_INGRESS_PREPARE_HOST")
	if raw := os.Getenv("KRILL_LINK_INGRESS_ACME_LETS_ENCRYPT"); raw != "" && host == "" {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return errors.New("KRILL_LINK_INGRESS_ACME_LETS_ENCRYPT must be a boolean")
		}
		if enabled {
			return errors.New("installed ingress Let's Encrypt requires KRILL_LINK_INGRESS_PREPARE_HOST")
		}
	}
	var plan traefik.InstalledIngressPlan
	var cfg config.Config
	if host != "" || os.Getenv("KRILL_LINK_INGRESS_ACME_DIRECTORY") != "" {
		cfg, err = config.Load()
		if err != nil {
			return errors.New("load the installed client environment before ingress start")
		}
		plan, err = inspectFixedIngressPlan(ctx, api, cfg)
		if err == nil {
			err = completeFixedIngressPlan(ctx, api, &plan)
		}
	} else {
		plan, err = readIngressBaseline(ctx, api)
	}
	if err != nil {
		return err
	}
	if _, err := ingressSystemctl(ctx, "stop", ingressRecoveryUnit); err != nil {
		return err
	}
	epoch, err := trial.Prepare(ctx, plan, ingressWindow)
	if err != nil {
		return err
	}
	if err := startInstalledIngress(ctx, api, trial, epoch, cfg); err != nil {
		return fmt.Errorf("%w; inspect status and use return to release the maintenance hold", err)
	}
	return nil
}

func rotateInstalledGatewayClient(ctx context.Context, t *traefik.InstalledIngressTrial) error {
	lock, err := t.LockOperator()
	if err != nil {
		return errors.New("installed ingress operator transition is busy or unknown")
	}
	var v traefik.InstalledIngressView
	var next [32]byte
	err = func() error {
		defer lock.Close()
		v, err = t.View(ctx)
		if err != nil {
			return err
		}
		if v.Plan.App == nil || v.Phase != traefik.InstalledIngressConfirmed || v.Released || v.Draining || v.Handoff != "" {
			return errors.New("gateway client rotation requires a settled confirmed application route")
		}
		if v.Rotation != nil {
			next = v.Rotation.Next
			return nil
		}
		if err := verifyIngressProcess(ctx); err != nil {
			return err
		}
		next, err = newIngressAppCredential()
		if err != nil {
			return err
		}
		return t.BeginGatewayRotation(ctx, v, next, time.Now().Add(link.IngressGatewayOverlap))
	}()
	if err != nil {
		return err
	}
	for {
		current, err := t.View(ctx)
		if err != nil {
			return err
		}
		if current.Epoch != v.Epoch || current.Plan.App == nil || current.Rotation != nil && current.Rotation.Next != next {
			return errors.New("installed gateway client rotation changed; inspect ingress status")
		}
		if current.Rotation == nil {
			if current.Plan.App.GatewayCert != next {
				return errors.New("gateway client rotation was not committed; inspect the installed Krill journal")
			}
			fmt.Printf("gateway_client_sha256=%x\n", next)
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("gateway client rotation outcome not yet known; inspect ingress status")
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func confirmInstalledApp(ctx context.Context, trial *traefik.InstalledIngressTrial, view traefik.InstalledIngressView, commit traefik.IngressCommit) error {
	if view.Plan.App == nil || view.Phase != traefik.InstalledIngressPending || view.Draining {
		return errors.New("confirmation requires a pending fixed application trial, not a panel-only or draining trial")
	}
	if err := verifyIngressProcess(ctx); err != nil {
		return err
	}
	graph, err := fetchIngressGraph(ctx, view.Plan.CandidateURL, view.Plan.Token)
	if err != nil {
		return err
	}
	if err := trial.ConfirmApp(ctx, view, graph, commit, func(ctx context.Context) error { return sameIngressLeaf(ctx, view.Plan) }); err != nil {
		return err
	}
	fmt.Printf("gateway=confirmed epoch=%s app_task=%s\n", view.Epoch, view.Plan.App.Binding.TaskID)
	return nil
}

func armIngressRecovery(ctx context.Context, trial *traefik.InstalledIngressTrial, epoch string) error {
	if _, err := ingressSystemctl(ctx, "start", ingressRecoveryUnit); err != nil {
		return err
	}
	armed, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return awaitIngress(armed, func(ctx context.Context) error { return trial.Armed(ctx, epoch) })
}

func startInstalledIngress(ctx context.Context, api *client.Client, trial *traefik.InstalledIngressTrial, epoch string, cfg config.Config) error {
	if err := stopIngressUnit(ctx, true); err != nil {
		return err
	}
	if err := checkIngressUpdateActors(ctx); err != nil {
		return err
	}
	view, err := trial.View(ctx)
	if err != nil || view.Epoch != epoch {
		return errors.New("maintenance intent changed before startup")
	}
	plan := view.Plan
	if plan.App != nil {
		if err := setIngressAppRoute(ctx, cfg, plan, true); err != nil {
			return err
		}
	}
	if _, err := ingressSystemctl(ctx, "start", ingressUnit); err != nil {
		return err
	}
	preflight := func(ctx context.Context) error {
		if err := verifyIngressProcess(ctx); err != nil {
			return err
		}
		if plan.App != nil {
			if _, err := fetchIngressGraph(ctx, plan.CandidateURL, plan.Token); err != nil {
				return err
			}
			if plan.ACME != nil {
				return nil
			}
			return sameIngressLeaf(ctx, plan)
		}
		if err := checkIngressNoSwarmRoutes(ctx, api); err != nil {
			return err
		}
		legacy, err := fetchIngressGraph(ctx, plan.LegacyURL, plan.Token)
		if err != nil {
			return err
		}
		expected, err := view.GuardGraph(legacy)
		if err != nil {
			return err
		}
		expected, err = canonicalIngressGraph(expected)
		if err != nil {
			return err
		}
		guarded, err := fetchIngressGraph(ctx, plan.CandidateURL, plan.Token)
		if err != nil || !bytes.Equal(guarded, expected) {
			return errors.New("maintenance-only publisher did not prove the expected protected graph")
		}
		return sameIngressLeaf(ctx, plan)
	}
	ready, cancel := context.WithTimeout(ctx, 12*time.Second)
	err = awaitIngress(ready, preflight)
	cancel()
	if err != nil {
		return err
	}
	if view.Plan.OperationID == "" {
		if err := armIngressRecovery(ctx, trial, epoch); err != nil {
			return err
		}
	} else if err := trial.Armed(ctx, epoch); err != nil {
		return err
	}
	if err := trial.Apply(ctx, epoch, preflight); err != nil {
		return err
	}
	var task string
	err = awaitIngress(ctx, func(ctx context.Context) error {
		if err := sameIngressLeaf(ctx, plan); err != nil {
			return err
		}
		if plan.App != nil {
			graph, err := fetchIngressGraph(ctx, plan.CandidateURL, plan.Token)
			if err != nil {
				return err
			}
			var observeErr error
			var generation string
			task, generation, observeErr = trial.AppWitness(ctx, epoch, graph)
			if observeErr == nil && plan.OperationID != "" {
				return trial.RecordPending(ctx, epoch, task, generation)
			}
			return observeErr
		}
		task, err = trial.Witness(ctx, epoch)
		return err
	})
	if err != nil {
		return err
	}
	fmt.Printf("gateway=pending epoch=%s service=%s task=%s deadline=%s admission=closed\n", epoch, plan.Baseline.Service, task, view.Due.UTC().Format(time.RFC3339))
	return nil
}

func restoreInstalledIngress(ctx context.Context, api *client.Client, trial *traefik.InstalledIngressTrial, view traefik.InstalledIngressView) error {
	if !view.Released && view.Plan.App != nil {
		if err := trial.QuiesceApp(ctx, view, func(ctx context.Context) error { return stopIngressApp(ctx, api, *view.Plan.App) }); err != nil {
			return err
		}
	}
	if err := trial.Return(ctx, view); err != nil {
		return err
	}
	if !view.Released {
		if view.Plan.App != nil {
			cfg, err := config.Load()
			if err != nil {
				return errors.New("load the installed client environment before releasing the writer hold")
			}
			if err := setIngressAppRoute(ctx, cfg, view.Plan, false); err != nil {
				return err
			}
		} else if err := stopIngressUnit(ctx, false); err != nil {
			return err
		}
		verify := func(ctx context.Context) error { return sameIngressLeaf(ctx, view.Plan) }
		if err := awaitIngress(ctx, func(ctx context.Context) error { return trial.Release(ctx, view.Epoch, verify) }); err != nil {
			return fmt.Errorf("legacy gateway return is unverified; ingress ownership retained: %w", err)
		}
	}
	return nil
}

func returnInstalledIngress(ctx context.Context, api *client.Client, trial *traefik.InstalledIngressTrial, view traefik.InstalledIngressView) error {
	if err := restoreInstalledIngress(ctx, api, trial, view); err != nil {
		return err
	}
	if _, err := ingressSystemctl(ctx, "start", ingressUnit); err != nil {
		return err
	}
	if view.Plan.ACME != nil {
		direct := "unverified"
		if _, err := observeIngressApp(ctx, view.Plan.Host, nil); err == nil {
			direct = "trusted"
		}
		fmt.Printf("gateway=legacy epoch=%s service=%s admission=closed direct_tls=%s\n", view.Epoch, view.Plan.Baseline.Service, direct)
		return nil
	}
	if view.Plan.App == nil {
		if err := awaitIngress(ctx, func(ctx context.Context) error { return sameIngressLeaf(ctx, view.Plan) }); err != nil {
			return fmt.Errorf("legacy gateway returned, but direct route readiness is unverified: %w", err)
		}
	}
	fmt.Printf("gateway=legacy epoch=%s service=%s admission=closed\n", view.Epoch, view.Plan.Baseline.Service)
	return nil
}

func sameIngressLeaf(ctx context.Context, plan traefik.InstalledIngressPlan) error {
	var got [32]byte
	var err error
	if plan.App != nil {
		roots, err := plan.CertificateRoots()
		if err != nil {
			return err
		}
		got, err = observeIngressApp(ctx, plan.Host, roots)
		if err != nil || plan.ACME != nil {
			return err
		}
	} else {
		got, err = observeIngressPanel(ctx, plan.Host)
	}
	if err != nil {
		return err
	}
	if got != plan.Leaf {
		return errors.New("the direct HTTPS leaf changed")
	}
	return nil
}

func awaitIngress(ctx context.Context, check func(context.Context) error) error {
	for {
		err := check(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func ingressStatus(ctx context.Context, api *client.Client) error {
	if _, err := os.Lstat(ingressStateDir + "/trial"); err == nil {
		trial, err := traefik.OpenInstalledIngressTrial(api, ingressStateDir, false)
		if err != nil {
			return err
		}
		view, err := trial.View(ctx)
		if err != nil || view.Epoch == "" {
			return errors.Join(errors.New("installed ingress intent is unknown"), err)
		}
		if !view.Released {
			if view.Plan.OperationID != "" {
				cfg, err := config.Load()
				if err != nil {
					return errors.New("load the installed client environment to inspect the API trial")
				}
				trial.SetReturnFence(installedOperations(cfg).returnHeld)
			}
			if view.Plan.App != nil {
				expires, err := ingressGatewayClientExpiry(view.Plan.App.GatewayCert)
				if err != nil {
					return err
				}
				fmt.Printf("gateway_client_not_after=%s gateway_client_sha256=%x\n", expires.UTC().Format(time.RFC3339), view.Plan.App.GatewayCert)
				if view.Rotation != nil {
					phase := "staged"
					if view.Rotation.Committed {
						phase = "committed"
					}
					fmt.Printf("gateway_client_rotation=%s\n", phase)
				}
			}
			if view.Plan.App != nil && !view.Draining && (view.Phase == traefik.InstalledIngressPending || view.Phase == traefik.InstalledIngressConfirmed) {
				graph, err := fetchIngressGraph(ctx, view.Plan.CandidateURL, view.Plan.Token)
				if err != nil {
					return err
				}
				task, generation, err := trial.AppWitness(ctx, view.Epoch, graph)
				if err != nil {
					return err
				}
				if view.Deploy != nil {
					fmt.Printf("gateway=%s epoch=%s service=%s task=%s generation=%s sealed_app_task=%s deployment=%d handoff=%s\n",
						view.Phase, view.Epoch, view.Plan.Baseline.Service, task, generation, view.Plan.App.Binding.TaskID, view.Deploy.ID, view.Deploy.Phase)
					return nil
				}
				fmt.Printf("gateway=%s epoch=%s service=%s task=%s generation=%s app_task=%s\n", view.Phase, view.Epoch, view.Plan.Baseline.Service, task, generation, view.Plan.App.Binding.TaskID)
				return nil
			}
			fmt.Printf("gateway=%s epoch=%s service=%s deadline=%s admission=closed\n", view.Phase, view.Epoch, view.Plan.Baseline.Service, view.Due.UTC().Format(time.RFC3339))
			if view.Phase == traefik.InstalledIngressPending && view.Plan.App == nil {
				_, err := trial.Witness(ctx, view.Epoch)
				return err
			}
			return trial.CheckMaintenance(ctx, view.Epoch)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	legacy, err := traefik.InspectLegacyIngressGateway(ctx, api)
	if err != nil {
		return err
	}
	fmt.Printf("gateway=legacy service=%s version=%d task=%s admission=closed\n", legacy.Service, legacy.Version, legacy.Task)
	return nil
}

func runIngressRecovery(ctx context.Context) (result error) {
	setup, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if !installedIngressHost(setup) || !inIngressUnit(ingressRecoveryUnit) {
		return errors.New("installed ingress recovery must run in its systemd unit")
	}
	api, err := localIngressDocker()
	if err != nil {
		return err
	}
	defer api.Close()
	trial, err := traefik.OpenInstalledIngressTrial(api, ingressStateDir, false)
	if err != nil {
		return err
	}
	view, err := trial.View(setup)
	if err != nil {
		return err
	}
	if view.Plan.OperationID != "" && !view.Released {
		defer func(epoch string) {
			result = errors.Join(result, resumeExpiredIngress(trial, epoch))
		}(view.Epoch)
	}
	err = trial.Watch(ctx, view)
	if !errors.Is(err, traefik.ErrInstalledIngressNotQuiesced) {
		return err
	}
	lock, err := trial.LockOperator()
	if err != nil {
		return err
	}
	defer lock.Close()
	view, err = trial.View(ctx)
	if err != nil || view.Released || view.Phase == traefik.InstalledIngressConfirmed || view.Phase == traefik.InstalledIngressReturned {
		return err
	}
	drain, cancelDrain := context.WithTimeout(ctx, 30*time.Second)
	defer cancelDrain()
	if err := trial.QuiesceApp(drain, view, func(ctx context.Context) error { return stopIngressApp(ctx, api, *view.Plan.App) }); err != nil {
		return err
	}
	return trial.Return(ctx, view)
}

// An API watchdog can finish a previous process's restore on restart. Keep
// the hold and bring back only the management path; local trials are unchanged.
func resumeExpiredIngress(t *traefik.InstalledIngressTrial, epoch string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	v, err := t.View(ctx)
	if err != nil || v.Epoch != epoch || v.Released || !v.Draining {
		return err
	}
	lock, err := t.LockOperator()
	if err != nil {
		return err
	}
	defer lock.Close()
	v, err = t.View(ctx)
	if err != nil || v.Epoch != epoch || v.Released || !v.Draining || v.Plan.OperationID == "" {
		return err
	}
	if err := verifyInstalledUnits(ctx); err != nil {
		return err
	}
	return resumeIngressService(ctx)
}

func localIngressDocker() (*client.Client, error) {
	info, err := os.Lstat(ingressSocket)
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		return nil, errors.New("cannot verify the local Docker socket")
	}
	return client.NewClientWithOpts(client.WithHost("unix://"+ingressSocket), client.WithAPIVersionNegotiation())
}

func installedIngressHost(ctx context.Context) bool {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return false
	}
	init, err := os.ReadFile("/proc/1/comm")
	if err != nil || strings.TrimSpace(string(init)) != "systemd" {
		return false
	}
	installed, err := os.Lstat("/usr/local/bin/krill")
	if err != nil || !installed.Mode().IsRegular() || installed.Mode().Perm()&0o022 != 0 || installed.Sys().(*syscall.Stat_t).Uid != 0 {
		return false
	}
	running, err := os.Stat("/proc/self/exe")
	if err != nil || !os.SameFile(installed, running) {
		return false
	}
	out, err := ingressSystemctl(ctx, "show", "--value", "--property=FragmentPath", ingressUnit)
	return err == nil && strings.TrimSpace(out) == "/etc/systemd/system/krill.service"
}

func ingressSystemctl(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "/usr/bin/systemctl", append([]string{"--no-pager"}, args...)...)
	cmd.Env = []string{"LC_ALL=C"}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("systemd %s failed: %w", args[0], err)
	}
	return string(out), nil
}

func inIngressUnit(unit string) bool {
	return ingressPIDInUnit("self", unit)
}

func ingressPIDInUnit(pid, unit string) bool {
	data, err := os.ReadFile("/proc/" + pid + "/cgroup")
	return err == nil && strings.TrimSpace(string(data)) == "0::/system.slice/"+unit
}

func verifyRecoveryUnit(ctx context.Context) error {
	enabled, err := ingressSystemctl(ctx, "is-enabled", ingressRecoveryUnit)
	if err != nil || strings.TrimSpace(enabled) != "enabled" {
		return errors.New("installed ingress recovery unit must be enabled persistently")
	}
	path, err := ingressSystemctl(ctx, "show", "--value", "--property=FragmentPath", ingressRecoveryUnit)
	if err != nil || strings.TrimSpace(path) != "/etc/systemd/system/"+ingressRecoveryUnit {
		return errors.New("cannot verify the installed ingress recovery unit")
	}
	return nil
}

func ingressUnitState(ctx context.Context) (map[string]string, error) {
	out, err := ingressSystemctl(ctx, "show", "--property=ActiveState,MainPID,KillMode,Result,ExecMainStatus,ExecMainCode", ingressUnit)
	if err != nil {
		return nil, err
	}
	props := make(map[string]string)
	for line := range strings.SplitSeq(out, "\n") {
		if key, val, ok := strings.Cut(line, "="); ok {
			props[key] = val
		}
	}
	return props, nil
}

func verifyIngressProcess(ctx context.Context) error {
	state, err := ingressUnitState(ctx)
	if err != nil {
		return err
	}
	pid := state["MainPID"]
	n, err := strconv.Atoi(pid)
	if err != nil || n <= 1 || state["ActiveState"] != "active" || state["KillMode"] != "control-group" || !ingressPIDInUnit(strconv.Itoa(n), ingressUnit) {
		return errors.New("cannot verify the running Krill systemd process")
	}
	running, err := os.Stat("/proc/" + strconv.Itoa(n) + "/exe")
	installed, installErr := os.Stat("/proc/self/exe")
	if err != nil || installErr != nil || !os.SameFile(running, installed) {
		return errors.New("Krill systemd and the operator are not running the same installed binary")
	}
	return nil
}

func stopIngressUnit(ctx context.Context, clean bool) error {
	if _, err := ingressSystemctl(ctx, "stop", ingressUnit); err != nil {
		return err
	}
	state, err := ingressUnitState(ctx)
	if err != nil {
		return err
	}
	if state["MainPID"] != "0" || state["ActiveState"] != "inactive" || (clean && (state["Result"] != "success" || state["ExecMainStatus"] != "0" || state["ExecMainCode"] != "1")) {
		return errors.New("cannot verify quiescence of the Krill systemd unit")
	}
	data, err := os.ReadFile("/sys/fs/cgroup/system.slice/krill.service/cgroup.events")
	if !errors.Is(err, os.ErrNotExist) && (err != nil || !strings.Contains("\n"+string(data), "\npopulated 0\n")) {
		return errors.New("the Krill systemd cgroup is not empty")
	}
	return nil
}

func checkIngressUpdateActors(ctx context.Context) error {
	out, err := ingressSystemctl(ctx, "list-units", "--all", "--plain", "--no-legend", "krill-update-restart.*", "krill-update-revert.*")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(out, "\n") {
		if fields := strings.Fields(line); len(fields) != 0 && (len(fields) < 3 || fields[2] != "inactive") {
			return errors.New("managed update or rollback systemd actor is active or unknown")
		}
	}
	jobs, err := ingressSystemctl(ctx, "list-jobs", "--no-legend")
	if err != nil {
		return err
	}
	if strings.Contains(jobs, "krill-update-restart.") || strings.Contains(jobs, "krill-update-revert.") {
		return errors.New("managed update or rollback systemd actor is queued")
	}
	return nil
}
