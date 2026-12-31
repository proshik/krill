package server

import (
	"net/http"
	"sort"
	"strconv"

	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/orgnet"
	"github.com/proshik/krill/internal/web/i18n"
	"github.com/proshik/krill/internal/web/templates"
)

// home sends the user into their first organization's dashboard (the app shell),
// so opening the app lands on the real interface rather than the standalone org
// list. Only when the user has no organization yet do we fall back to /orgs to
// create one.
func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	orgs, err := s.q.ListOrganizationsForUser(r.Context(), auth.UserID(r.Context()))
	if err != nil {
		logFrom(r).Error("home: failed to list organizations", "err", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(orgs) == 0 {
		http.Redirect(w, r, "/orgs", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/orgs/"+strconv.FormatInt(orgs[0].ID, 10), http.StatusSeeOther)
}

func (s *Server) listOrgs(w http.ResponseWriter, r *http.Request) {
	orgs, err := s.q.ListOrganizationsForUser(r.Context(), auth.UserID(r.Context()))
	if err != nil {
		logFrom(r).Error("listOrgs: failed to list organizations", "err", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	renderPanel(w, r, templates.Orgs(orgs))
}

// orgSwitcher renders the sidebar org-switcher modal body: the user's
// organizations (the one named by the "current" query param highlighted) plus a
// create form. It is an HTMX partial loaded into the #org-switcher dialog.
func (s *Server) orgSwitcher(w http.ResponseWriter, r *http.Request) {
	orgs, err := s.q.ListOrganizationsForUser(r.Context(), auth.UserID(r.Context()))
	if err != nil {
		logFrom(r).Error("orgSwitcher: failed to list organizations", "err", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	current, _ := strconv.ParseInt(r.URL.Query().Get("current"), 10, 64)
	renderPanel(w, r, templates.OrgSwitcher(orgs, current))
}

func (s *Server) createOrg(w http.ResponseWriter, r *http.Request) {
	name := r.FormValue("name")
	o, err := s.org.CreateOrg(r.Context(), auth.UserID(r.Context()), name)
	if err != nil {
		logFrom(r).Error("createOrg: failed to create organization", "err", err, "name", name)
		s.flashErrErr(w, r, "flash.err.create_org", err)
		return
	}
	logFrom(r).Info("organization created", "org_id", o.ID, "name", o.Name)

	// Every organization gets its own overlay network, so its apps and DB
	// instances never resolve or reach another tenant's services by name.
	// A half-made organization (a row with no working network) must not
	// survive: an org that can never deploy anything is worse than none.
	netName := orgnet.Name(o.ID)
	if _, err := s.engine.NetworkEnsure(r.Context(), netName); err != nil {
		logFrom(r).Error("could not create the organization network", "err", err, "org_id", o.ID)
		if derr := s.q.DeleteOrganization(r.Context(), o.ID); derr != nil {
			logFrom(r).Error("could not roll back an organization left without a network", "err", derr, "org_id", o.ID)
		}
		s.flashErrT(w, r, "flash.err.org_network")
		http.Redirect(w, r, "/orgs", http.StatusSeeOther)
		return
	}
	if err := s.q.SetOrganizationNetwork(r.Context(), db.SetOrganizationNetworkParams{ID: o.ID, NetworkName: netName}); err != nil {
		logFrom(r).Error("could not store the organization network", "err", err, "org_id", o.ID)
	} else {
		// Nothing of this organization was ever on the shared network, so the
		// startup migration has nothing to do for it. Without this the next
		// restart would redeploy every service it acquires in the meantime —
		// rebuilding Dockerfile apps and waiting on databases — purely to move
		// them where they already are.
		//
		// Only when the name was actually recorded, though. Marking an
		// organization migrated without a network_name is unrepairable: the
		// migration skips anything already flagged, so it would never write the
		// missing name, and every app of that organization would fall back to
		// the shared network forever. Leaving it unflagged costs one redundant
		// pass on the next boot, which also repairs the name.
		if err := s.q.MarkOrganizationNetworkMigrated(r.Context(), o.ID); err != nil {
			// Harmless: the next startup does one redundant (idempotent) pass.
			logFrom(r).Error("could not mark the organization as already on its own network", "err", err, "org_id", o.ID)
		}
	}

	// The gateway lives in every organization network; until it joins this one,
	// nothing deployed here is reachable from outside. The reconcile is
	// requested, not performed: it recreates the Traefik task and rebinds
	// :80/:443, and creating an organization needs no role — doing it inline
	// would let a loop of POST /orgs hold ingress down for every tenant.
	if s.reconcileGateway != nil {
		s.reconcileGateway()
	}
	if s.obs.ctl != nil {
		s.obs.ctl.TriggerNetworks()
	}

	s.flashOK(w, r, "flash.ok.org_created")
	http.Redirect(w, r, "/orgs/"+strconv.FormatInt(o.ID, 10), http.StatusSeeOther)
}

// orgDashboard renders the projects page: every project with its
// environments' health and, for instance operators, the cluster strip.
// ?new=project opens the create sheet (admins).
func (s *Server) orgDashboard(w http.ResponseWriter, r *http.Request) {
	o, role, ok := s.loadOrg(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	rows, err := s.q.ListProjectsWithCounts(ctx, o.ID)
	if err != nil {
		logFrom(r).Error("orgDashboard: failed to list projects", "err", err, "org_id", o.ID)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	projIDs := make([]int64, 0, len(rows))
	for _, p := range rows {
		projIDs = append(projIDs, p.ID)
	}
	var envs []db.Environment
	if len(projIDs) > 0 {
		if envs, err = s.q.ListEnvironmentsByProjectIDs(ctx, projIDs); err != nil {
			logFrom(r).Error("orgDashboard: list environments", "err", err, "org_id", o.ID)
		}
	}
	envIDs := make([]int64, 0, len(envs))
	for _, e := range envs {
		envIDs = append(envIDs, e.ID)
	}
	var apps []db.Application
	if len(envIDs) > 0 {
		if apps, err = s.q.ListApplicationsByEnvironmentIDs(ctx, envIDs); err != nil {
			logFrom(r).Error("orgDashboard: list applications", "err", err, "org_id", o.ID)
		}
	}
	s.deriveCardStatuses(ctx, apps, nil)
	type tally struct{ apps, failed, stopped, notDeployed, deploying int }
	byEnv := map[int64]*tally{}
	mini := map[int64][]string{}
	for _, a := range apps {
		t := byEnv[a.EnvironmentID]
		if t == nil {
			t = &tally{}
			byEnv[a.EnvironmentID] = t
		}
		t.apps++
		kind, _ := templates.AppState(ctx, a.Status)
		switch kind {
		case "err":
			t.failed++
		case "warn":
			t.deploying++
		case "idle":
			if a.Status == deploy.StatusNotDeployed {
				t.notDeployed++
			} else {
				t.stopped++
			}
		}
		mini[a.EnvironmentID] = append(mini[a.EnvironmentID], kind)
	}
	envsByProject := map[int64][]db.Environment{}
	for _, e := range envs {
		envsByProject[e.ProjectID] = append(envsByProject[e.ProjectID], e)
	}
	cards := make([]templates.ProjectCard, 0, len(rows))
	for _, p := range rows {
		pc := templates.ProjectCard{Project: db.Project{
			ID: p.ID, OrganizationID: p.OrganizationID, Name: p.Name,
			Slug: p.Slug, Description: p.Description, CreatedAt: p.CreatedAt,
		}}
		pe := envsByProject[p.ID]
		sort.SliceStable(pe, func(i, j int) bool { return pe[i].CreatedAt.Before(pe[j].CreatedAt) })
		for i, e := range pe {
			row := templates.ProjectEnv{ID: e.ID, Name: e.Name}
			t := byEnv[e.ID]
			switch {
			case t == nil:
				row.StateKind, row.StateText = "idle", i18n.T(ctx, "projects.no_apps")
			case t.failed > 0:
				row.StateKind, row.StateText = "err", i18n.Tn(ctx, "projects.n_failed", t.failed)
			case t.deploying > 0:
				row.StateKind, row.StateText = "warn", i18n.Tf(ctx, "projects.n_deploying", t.deploying)
			case t.stopped > 0:
				row.StateKind, row.StateText = "idle", i18n.Tf(ctx, "projects.n_stopped", t.stopped)
			case t.notDeployed > 0:
				row.StateKind, row.StateText = "idle", i18n.Tf(ctx, "projects.n_not_deployed", t.notDeployed)
			default:
				row.StateKind, row.StateText = "ok", i18n.T(ctx, "projects.all_online")
			}
			pc.Envs = append(pc.Envs, row)
			if i == 0 {
				pc.Mini = mini[e.ID]
			}
		}
		cards = append(cards, pc)
	}
	var cluster []templates.ClusterNode
	if auth.IsInstanceAdmin(ctx) {
		for _, n := range s.nodeSummaries(ctx) {
			cn := templates.ClusterNode{Name: n.Node, CPU: "—", Mem: "—"}
			if !n.Stale && n.NCPU > 0 {
				cn.CPU = strconv.Itoa(int(n.CPUPct+0.5)) + "%"
			}
			var mem int
			if !n.Stale && n.MemTotal > 0 {
				mem = int(n.MemUsed * 100 / n.MemTotal)
				cn.Mem = strconv.Itoa(mem) + "%"
			}
			switch {
			case mem >= 85:
				cn.StateKind, cn.StateText = "warn", i18n.Tf(ctx, "canvas.memory_pct", mem)
			case n.Stale || n.NCPU <= 0 || n.MemTotal <= 0:
				cn.StateKind, cn.StateText = "idle", i18n.T(ctx, "projects.node_stale")
			default:
				cn.StateKind, cn.StateText = "ok", i18n.T(ctx, "nodes.state_ready")
			}
			cluster = append(cluster, cn)
		}
	}
	newProject := r.URL.Query().Get("new") == "project" && isAdminRole(role)
	renderPanel(w, r, templates.OrgDashboard(o, role, cards, cluster, newProject))
}
