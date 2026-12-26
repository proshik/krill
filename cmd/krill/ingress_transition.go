package main

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/docker/docker/client"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/proshik/krill/internal/link"

	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/traefik"
)

const installedEnvironment = "/etc/krill/krill.env"
const installedExecutable = "/usr/local/bin/krill"
const systemdRun = "/usr/bin/systemd-run"

func transitionUnit(dispatch string) string {
	return "krill-ingress-transition-" + dispatch + ".service"
}

func validIngressDropIn(unit, path, dir string) bool {
	if path == "" {
		return true
	}
	if unit != ingressUnit || path != filepath.Join(dir, "10-krill-update.conf") {
		return false
	}
	// Only the exact persistent override written by selfupdate.writeDropIn.
	const want = "[Unit]\nStartLimitIntervalSec=0\n"
	for _, p := range []string{dir, path} {
		info, err := os.Lstat(p)
		if err != nil || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0022 != 0 {
			return false
		}
		if p == dir && !info.IsDir() || p == path && (!info.Mode().IsRegular() || info.Size() != int64(len(want)) || info.Sys().(*syscall.Stat_t).Nlink != 1) {
			return false
		}
	}
	body, err := os.ReadFile(path)
	return err == nil && string(body) == want
}

// The post-stop process must outlive a stop already accepted by PID 1.
// systemctl prints TimeoutStopUSec as a timespan (for example "1min 30s").
const maxIngressStop = 4 * time.Minute

func stopFitsResume(value string) bool {
	span := strings.NewReplacer("min", "m", " ", "").Replace(value)
	d, err := time.ParseDuration(span)
	return err == nil && d > 0 && d <= maxIngressStop
}

func verifyTransitionHost(ctx context.Context) error {
	limit, err := ingressSystemctl(ctx, "show", "--value", "--property=TimeoutStopUSec", ingressUnit)
	if err != nil || !stopFitsResume(strings.TrimSpace(limit)) {
		return errOperationStorage
	}
	if verifyIngressProcess(ctx) != nil || os.Getenv("INVOCATION_ID") == "" {
		return errOperationStorage
	}
	return verifyInstalledUnits(ctx)
}

func verifyInstalledUnits(ctx context.Context) error {
	if !installedIngressHost(ctx) || verifyRecoveryUnit(ctx) != nil {
		return errOperationStorage
	}
	for _, path := range []string{installedEnvironment, systemdRun, "/usr/bin/systemctl", "/etc/systemd/system/" + ingressUnit, "/etc/systemd/system/" + ingressRecoveryUnit} {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 || path == installedEnvironment && info.Mode().Perm() != 0600 || path == systemdRun && info.Mode().Perm()&0100 == 0 {
			return errOperationStorage
		}
	}
	for _, unit := range []string{ingressUnit, ingressRecoveryUnit} {
		out, err := ingressSystemctl(ctx, "show", "--property=DropInPaths,User,ExecStart,EnvironmentFiles,NeedDaemonReload", unit)
		if err != nil {
			return err
		}
		want := installedExecutable
		if unit == ingressRecoveryUnit {
			want += " ingress-recover"
		}
		_, rest, found := strings.Cut("\n"+out, "\nDropInPaths=")
		paths, _, _ := strings.Cut(rest, "\n")
		if !found || !validIngressDropIn(unit, paths, "/etc/systemd/system/krill.service.d") || !strings.Contains(out, "argv[]="+want+" ;") || !strings.Contains(out, "path="+installedExecutable+" ;") || !strings.Contains(out, "User=root\n") || !strings.Contains(out, "NeedDaemonReload=no\n") {
			return errOperationStorage
		}
		if unit == ingressUnit && !strings.Contains(out, "EnvironmentFiles="+installedEnvironment+" (ignore_errors=no)\n") {
			return errOperationStorage
		}
	}
	return nil
}

func dispatchInactive(ctx context.Context, dispatch string) (bool, error) {
	unit := transitionUnit(dispatch)
	active, err := ingressSystemctl(ctx, "list-units", "--all", "--no-legend", "--plain", unit)
	if err != nil || strings.TrimSpace(active) != "" {
		return false, err
	}
	jobs, err := ingressSystemctl(ctx, "list-jobs", "--no-legend")
	return err == nil && !strings.Contains(jobs, unit), err
}

func launchTransition(ctx context.Context, dispatch string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, systemdRun, "--quiet", "--collect", "--unit="+transitionUnit(dispatch),
		"--property=Type=exec", "--property=Restart=no", "--property=RuntimeMaxSec=120s", "--property=TimeoutStopSec=300s",
		"--property=NoNewPrivileges=true", "--property=ProtectHome=read-only", "--property=ProtectKernelTunables=true",
		"--property=EnvironmentFile="+installedEnvironment,
		"--property=ExecStopPost="+installedExecutable+" ingress-resume "+dispatch,
		installedExecutable, "ingress-transition", dispatch)
	cmd.Env = []string{"LC_ALL=C"}
	return cmd.Run()
}

func (op *ingressOperation) canResumeService(dispatch string, v traefik.InstalledIngressView) bool {
	if op == nil || op.ID != v.Plan.OperationID || op.Epoch == "" || op.Epoch != v.Epoch || op.Start.Dispatch != v.Plan.StartDispatch {
		return false
	}
	a := op.lastReturn()
	if a == nil {
		if v.Phase != "prepared" && v.Phase != "armed" {
			return false
		}
		a = &op.Start
	} else if !v.Draining && !v.Released {
		return false
	}
	return a.Dispatch == dispatch && (a.State == "running" || a.State == "failed")
}

// systemd runs this even if the main process was killed after systemctl stop.
// Never resume the transition: krill.service selects its mode from the journal.
func resumeIngressTransition(dispatch string) error {
	unit := transitionUnit(dispatch)
	if _, err := hex.DecodeString(dispatch); err != nil || len(dispatch) != 32 || !inIngressUnit(unit) {
		return errOperationStorage
	}
	ctx, cancel := context.WithTimeout(context.Background(), maxIngressStop+30*time.Second)
	defer cancel()
	pid, err := ingressSystemctl(ctx, "show", "--value", "--property=ControlPID", unit)
	if err != nil || strings.TrimSpace(pid) != strconv.Itoa(os.Getpid()) {
		return errOperationStorage
	}
	cfg, err := config.Load()
	if err != nil || !cfg.AgentAPIEnabled || cfg.SecretKey == "" || !ingressUsesLocalDocker(cfg.DockerHost) {
		return errOperationStorage
	}
	secret.Init(cfg.SecretKey)
	store := installedOperations(cfg)
	b, err := store.load()
	if err != nil {
		return err
	}
	op := b.current()
	if op == nil || op.Epoch == "" {
		return nil
	}
	actor := op.lastReturn()
	if actor == nil {
		actor = &op.Start
	}
	if actor.Dispatch != dispatch || actor.State != "running" && actor.State != "failed" {
		return nil
	}
	// PID 1 can keep a stop job long after the worker dies. Wait outside
	// operator.lock and re-read both the dispatch and the epoch afterwards.
	if err := awaitIngress(ctx, func(ctx context.Context) error {
		job, err := ingressSystemctl(ctx, "show", "--value", "--property=Job", ingressUnit)
		if err != nil {
			return err
		}
		if strings.TrimSpace(job) != "" {
			return errors.New("Krill service job pending")
		}
		return nil
	}); err != nil {
		return err
	}
	unlock, err := lockIngressOperation(ctx, store)
	if err != nil {
		return err
	}
	defer unlock()
	engine, err := localIngressDocker()
	if err != nil {
		return err
	}
	defer engine.Close()
	_, v, err := operationTrial(ctx, engine, store)
	if err != nil {
		return err
	}
	b, err = store.load()
	if err != nil {
		return err
	}
	if !b.current().canResumeService(dispatch, v) {
		return nil
	}
	if v.Plan.ManagementBinding != managementBinding(cfg) || verifyInstalledUnits(ctx) != nil {
		return errOperationStorage
	}
	return resumeIngressService(ctx)
}

func resumeIngressService(ctx context.Context) error {
	// Never cancel a stop still being processed by PID 1.
	return awaitIngress(ctx, func(ctx context.Context) error {
		_, err := ingressSystemctl(ctx, "--job-mode=fail", "start", ingressUnit)
		return err
	})
}

func runIngressTransition(dispatch string) error {
	if _, err := hex.DecodeString(dispatch); err != nil || len(dispatch) != 32 || !inIngressUnit(transitionUnit(dispatch)) {
		return errOperationStorage
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 95*time.Second)
	defer cancel()
	pid, err := ingressSystemctl(ctx, "show", "--value", "--property=MainPID", transitionUnit(dispatch))
	if err != nil || strings.TrimSpace(pid) != strconv.Itoa(os.Getpid()) {
		return errOperationStorage
	}
	cfg, err := config.Load()
	if err != nil || !cfg.AgentAPIEnabled || cfg.SecretKey == "" || !ingressUsesLocalDocker(cfg.DockerHost) {
		return errOperationStorage
	}
	secret.Init(cfg.SecretKey)
	store := installedOperations(cfg)
	var unlock func()
	pickup, cancelPickup := context.WithTimeout(ctx, 5*time.Second)
	err = awaitIngress(pickup, func(ctx context.Context) error {
		var lockErr error
		unlock, lockErr = lockIngressOperation(ctx, store)
		return lockErr
	})
	cancelPickup()
	if err != nil {
		return err
	}
	defer unlock()
	if err := verifyTransitionHost(ctx); err != nil {
		return err
	}
	invocation, err := ingressSystemctl(ctx, "show", "--value", "--property=InvocationID", ingressUnit)
	if err != nil {
		return err
	}
	b, err := store.load()
	if err != nil || b.current() == nil {
		return errOperationStorage
	}
	op := b.current()
	actor := op.lastReturn()
	verb := "return"
	if actor == nil {
		actor = &op.Start
		verb = "start"
	}
	if !actor.claimable(dispatch, strings.TrimSpace(invocation)) {
		return errOperationStorage
	}
	engine, err := localIngressDocker()
	if err != nil {
		return err
	}
	defer engine.Close()
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if !actor.authorized(ctx, pool) {
		return errors.New("ingress operator no longer authorized")
	}
	actor.State = "running"
	if err := store.save(b); err != nil {
		return err
	}
	controller := ingressController{cfg: cfg, pool: pool}
	if verb == "start" {
		err = controller.executeStart(ctx, engine, store, b)
	} else {
		err = controller.executeReturn(ctx, engine, store, b)
	}
	actor.State = "succeeded"
	if err != nil {
		actor.State = "failed"
		actor.Reason = verb + "_unverified"
	}
	slog.Info("ingress transition finished", "operation", op.ID, "action", verb, "state", actor.State, "attempt", actor.Attempt, "token_id", actor.TokenID, "user_id", actor.UserID, "org_id", actor.OrgID)
	return errors.Join(err, store.save(b))
}

func (c *ingressController) executeStart(ctx context.Context, engine *client.Client, store operationStore, b operationBook) error {
	writer, err := gatewayStartLock(ctx, gatewayLockPath, ingressStateDir)
	if err != nil {
		return err
	}
	defer writer.Close()
	op := b.current()
	_, prior, err := operationTrial(ctx, engine, store)
	if err != nil || prior.Epoch != "" && !prior.Released || op.Epoch != "" || !time.Now().Before(op.Prepare.Expires) {
		return errOperationStorage
	}
	q := db.New(c.pool)
	if n, err := q.CountRunningDeployments(ctx); err != nil || n != 0 {
		return errors.New("deployment busy")
	}
	if n, err := q.CountMigratingDBInstances(ctx); err != nil || n != 0 {
		return errors.New("database migration busy")
	}
	plan, binding, err := c.prepared(ctx, engine, prior.Epoch)
	if err != nil || binding != op.Binding {
		return errors.New("prepared ingress changed")
	}
	if !op.Start.authorized(ctx, c.pool) {
		return errOperationStorage
	}
	t, err := traefik.OpenInstalledIngressTrial(engine, ingressStateDir, true)
	if err != nil {
		return err
	}
	t.SetReturnFence(store.returnHeld)
	if err := completeFixedIngressPlan(ctx, engine, &plan); err != nil {
		return err
	}
	// A revoke that passed the nonblocking guard before we acquired
	// operator.lock may still be committing. Drain it before owning the gateway.
	if err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		return link.CheckIngressSelection(ctx, tx, plan.Host, plan.App.Binding.OrgID, plan.App.Binding.AppID)
	}); err != nil {
		return err
	}
	if !op.Start.authorized(ctx, c.pool) {
		return errOperationStorage
	}
	plan.OperationID, plan.StartDispatch = op.ID, op.Start.Dispatch
	if _, err := ingressSystemctl(ctx, "stop", ingressRecoveryUnit); err != nil {
		return err
	}
	epoch, err := t.Prepare(ctx, plan, ingressWindow)
	if err != nil {
		return err
	}
	op.Epoch = epoch
	if err := store.save(b); err != nil {
		return err
	}
	if err := armIngressRecovery(ctx, t, epoch); err != nil {
		// No route or gateway write has taken place. Only release a verified original baseline.
		v, readErr := t.View(ctx)
		if readErr == nil && v.Epoch == epoch && (v.Phase == "prepared" || v.Phase == "armed") {
			if revertErr := t.Return(ctx, v); revertErr == nil {
				if releaseErr := t.Release(ctx, epoch, func(ctx context.Context) error { return sameIngressLeaf(ctx, plan) }); releaseErr == nil {
					op.Released = true
				}
			}
		}
		return err
	}
	err = startInstalledIngress(ctx, engine, t, epoch, c.cfg)
	v, readErr := t.View(ctx)
	if readErr == nil && v.Epoch == epoch {
		readErr = op.reconcile(v)
	}
	if err != nil || readErr != nil || op.Task == "" {
		return errors.New("installed start not witnessed")
	}
	return nil
}

func (c *ingressController) executeReturn(ctx context.Context, engine *client.Client, store operationStore, b operationBook) error {
	op := b.current()
	t, v, err := operationTrial(ctx, engine, store)
	if err != nil || t == nil || v.Epoch != op.Epoch || v.Plan.OperationID != op.ID || !v.Draining || v.Released || v.Rotation != nil || v.Handoff != "" {
		return errOperationStorage
	}
	if err := returnPrerequisites(ctx, engine, c.cfg, v); err != nil {
		return err
	}
	transition, stop := context.WithTimeout(ctx, 80*time.Second)
	err = restoreInstalledIngress(transition, engine, t, v)
	stop()
	// Cancellation of the restore must not cancel management recovery. Read
	// the journal again, including when Release may have committed on timeout.
	resume, cancelResume := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancelResume()
	after, readErr := t.View(resume)
	if readErr != nil || !op.canResumeService(op.lastReturn().Dispatch, after) {
		return errOperationStorage
	}
	op.Released = after.Released
	if startErr := resumeIngressService(resume); startErr != nil {
		return errors.Join(err, startErr)
	}
	if !op.Released {
		return errors.Join(err, errors.New("return still held"))
	}
	if err != nil {
		return err
	}
	if v.Plan.ACME != nil {
		op.DirectTLS = "unverified"
		if _, e := observeIngressApp(ctx, v.Plan.Host, nil); e == nil {
			op.DirectTLS = "trusted"
		}
	} else {
		op.DirectTLS = "trusted"
	}
	return awaitIngress(ctx, func(ctx context.Context) error {
		if err := verifyIngressProcess(ctx); err != nil {
			return err
		}
		row, err := db.New(c.pool).GetPanelGateway(ctx)
		if err != nil {
			return err
		}
		return verifyStockProvider(ctx, v.Plan.LegacyURL, v.Plan.Token, row.State == "off")
	})
}
