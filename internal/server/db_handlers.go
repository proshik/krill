package server

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/dbservice"
	"github.com/proshik/krill/internal/oplock"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/web/i18n"
	"github.com/proshik/krill/internal/web/templates"
)

// createLogicalDatabase creates a database inside a running postgres instance of
// this org (form: instance_id, name, db_name?, username?). The physical DB and
// its owner user are provisioned synchronously via psql exec.
func (s *Server) createLogicalDatabase(w http.ResponseWriter, r *http.Request) {
	o, _, ok := s.loadOrg(w, r)
	if !ok {
		return
	}
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	e, ok := s.loadEnvironment(w, r, p.ID)
	if !ok {
		return
	}
	instID, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("instance_id")), 10, 64)
	if err != nil {
		s.flashErrT(w, r, "flash.err.invalid_database")
		return
	}
	inst, err := s.q.GetDBInstance(r.Context(), instID)
	if err != nil || inst.OrganizationID != o.ID {
		logFrom(r).Info("createLogicalDatabase: instance not in org", "instance_id", instID, "org_id", o.ID)
		http.NotFound(w, r)
		return
	}
	if inst.Engine != "postgres" {
		s.flashErrT(w, r, "flash.err.ldb_postgres_only")
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		s.flashErrT(w, r, "flash.err.engine_name_required")
		return
	}
	dbName := strings.TrimSpace(r.FormValue("db_name"))
	if dbName == "" {
		dbName = dbservice.SanitizeIdent(name)
	}
	username := strings.TrimSpace(r.FormValue("username"))
	if username == "" {
		username = dbName
	}
	if !dbservice.ValidIdent(dbName) || !dbservice.ValidIdent(username) {
		s.flashErrT(w, r, "flash.err.ldb_bad_ident")
		return
	}
	instPW, derr := secret.Dec(inst.SuperuserPassword)
	if derr != nil {
		logFrom(r).Error("createLogicalDatabase: instance password undecryptable", "err", derr, "instance_id", inst.ID)
		s.flashErrT(w, r, "flash.err.secret_undecryptable")
		return
	}
	di := dbservice.Instance{AppName: inst.AppName, Superuser: inst.Superuser, SuperuserPassword: instPW}
	if !s.dbsvc.InstanceRunning(r.Context(), di) {
		s.flashErrT(w, r, "flash.err.ldb_instance_down")
		return
	}
	pw, err := genPassword()
	if err != nil {
		logFrom(r).Error("createLogicalDatabase: password generation failed", "err", err)
		s.flashErrT(w, r, "flash.err.internal")
		return
	}
	ld, err := s.q.CreateLogicalDatabase(r.Context(), db.CreateLogicalDatabaseParams{
		InstanceID: inst.ID, EnvironmentID: e.ID, Name: name, DbName: dbName, Username: username, Password: secret.Enc(pw),
	})
	if err != nil {
		logFrom(r).Error("createLogicalDatabase: insert failed", "err", err, "environment_id", e.ID, "instance_id", inst.ID, "db_name", dbName)
		s.flashErrErr(w, r, "flash.err.create_generic", err)
		return
	}
	if err := s.dbsvc.ProvisionLogicalDB(r.Context(), di, dbservice.LogicalDB{DBName: dbName, Username: username, Password: pw}); err != nil {
		// The row is useless without the physical DB — roll it back and surface the error.
		if derr := s.q.DeleteLogicalDatabase(r.Context(), ld.ID); derr != nil {
			logFrom(r).Error("createLogicalDatabase: rollback row failed", "err", derr, "ldb_id", ld.ID)
		}
		logFrom(r).Error("createLogicalDatabase: provisioning failed", "err", err, "instance_id", inst.ID, "db_name", dbName)
		s.flashErrErr(w, r, "flash.err.ldb_provision", err)
		return
	}
	logFrom(r).Info("logical database created", "ldb_id", ld.ID, "environment_id", e.ID, "instance_id", inst.ID, "db_name", dbName)
	s.flashOK(w, r, "flash.ok.db_created")
	http.Redirect(w, r, envURL(o.ID, p.ID, e.ID)+"/databases", http.StatusSeeOther)
}

// loadLogicalDB parses {dbID} and verifies the logical database belongs to the
// org→proj→env chain (404 on any mismatch).
func (s *Server) loadLogicalDB(w http.ResponseWriter, r *http.Request) (db.LogicalDatabase, bool) {
	_, _, ok := s.loadOrg(w, r)
	if !ok {
		return db.LogicalDatabase{}, false
	}
	p, ok := s.loadProject(w, r)
	if !ok {
		return db.LogicalDatabase{}, false
	}
	e, ok := s.loadEnvironment(w, r, p.ID)
	if !ok {
		return db.LogicalDatabase{}, false
	}
	id, ok := pathID(r, "dbID")
	if !ok {
		http.NotFound(w, r)
		return db.LogicalDatabase{}, false
	}
	ld, err := s.q.GetLogicalDatabase(r.Context(), id)
	if err != nil || ld.EnvironmentID != e.ID {
		logFrom(r).Info("loadLogicalDB: not found in environment", "ldb_id", id, "environment_id", e.ID)
		http.NotFound(w, r)
		return db.LogicalDatabase{}, false
	}
	return ld, true
}

func (s *Server) logicalDatabaseDetail(w http.ResponseWriter, r *http.Request) {
	o, role, ok := s.loadOrg(w, r)
	if !ok {
		return
	}
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	e, ok := s.loadEnvironment(w, r, p.ID)
	if !ok {
		return
	}
	ld, ok := s.loadLogicalDB(w, r)
	if !ok {
		return
	}
	inst, err := s.q.GetDBInstance(r.Context(), ld.InstanceID)
	if err != nil {
		logFrom(r).Error("logicalDatabaseDetail: instance missing", "err", err, "ldb_id", ld.ID)
		http.NotFound(w, r)
		return
	}
	base := envURL(o.ID, p.ID, e.ID) + "/databases/" + strconv.FormatInt(ld.ID, 10)
	c := templates.LogicalDBCtx{Org: o, Role: role, Project: p, Env: e, LDB: ld, Inst: inst, Base: base}
	di := dbservice.Instance{AppName: inst.AppName, ExternalPort: inst.ExternalPort}
	// A connection string built from an undecryptable password would be copied
	// by the operator and silently fail to authenticate — show none instead.
	if ldPW, derr := secret.Dec(ld.Password); derr != nil {
		logFrom(r).Error("logicalDatabaseDetail: password undecryptable", "err", derr, "ldb_id", ld.ID)
	} else {
		dl := dbservice.LogicalDB{DBName: ld.DbName, Username: ld.Username, Password: ldPW}
		c.Internal = dbservice.PostgresURL("postgresql", di, dl)
		if inst.ExternalPort != nil {
			c.External = dbservice.PostgresExternalURL(di, dl, s.cfg.Host)
		}
	}
	if (role == "owner" || role == "admin") && inst.Engine == "postgres" {
		if pw, derr := secret.Dec(inst.SuperuserPassword); derr == nil {
			sctx, cancel := context.WithTimeout(r.Context(), connStatsTimeout)
			st, err := s.dbsvc.ConnectionStats(sctx, dbservice.Instance{AppName: inst.AppName, Superuser: inst.Superuser, SuperuserPassword: pw},
				dbservice.LogicalDB{DBName: ld.DbName, Username: ld.Username})
			cancel()
			if err != nil {
				logFrom(r).Warn("logicalDatabaseDetail: connection stats unavailable", "err", err, "ldb_id", ld.ID)
				c.ConnErr = true
			} else {
				c.Conn = &st
			}
		}
	}
	ctx := r.Context()
	envs, err := s.q.ListEnvironments(ctx, p.ID)
	if err != nil {
		logFrom(r).Error("logicalDatabaseDetail: list environments", "err", err, "project_id", p.ID)
	}
	c.Shell = s.envShell(ctx, o, role, p, e, envs, ld.Name+", "+p.Name+" "+e.Name, "databases", "page")
	running, _, _, _ := s.placement(ctx)
	if n := running[inst.AppName]; len(n) > 0 {
		c.Node = strings.Join(n, ", ")
	} else {
		c.Node = inst.NodeHostname
	}
	// The apps of the environment that link this database.
	if apps, err := s.q.ListApplicationsByEnvironment(ctx, e.ID); err == nil && len(apps) > 0 {
		ids := make([]int64, 0, len(apps))
		name := map[int64]string{}
		for _, a := range apps {
			ids = append(ids, a.ID)
			name[a.ID] = a.Name
		}
		vars := map[int64][]string{}
		var order []int64
		if links, err := s.q.ListDBLinksByApplicationIDs(ctx, ids); err == nil {
			for _, l := range links {
				if l.LogicalDatabaseID == nil || *l.LogicalDatabaseID != ld.ID {
					continue
				}
				if _, seen := vars[l.ApplicationID]; !seen {
					order = append(order, l.ApplicationID)
				}
				vars[l.ApplicationID] = append(vars[l.ApplicationID], l.VarName)
			}
		} else {
			logFrom(r).Warn("logicalDatabaseDetail: list links", "err", err)
		}
		for _, id := range order {
			c.Users = append(c.Users, templates.UsedBy{Name: name[id], Href: usedByAppURL(ctx, envURL(o.ID, p.ID, e.ID)+"/apps/"+strconv.FormatInt(id, 10)), Note: strings.Join(vars[id], ", ")})
		}
	}
	if role == "owner" || role == "admin" {
		dests, err := s.q.ListDestinationsByOrg(ctx, o.ID)
		if err != nil {
			logFrom(r).Error("logicalDatabaseDetail: list destinations", "err", err, "org_id", o.ID)
		}
		c.Backup = templates.BackupBlock{
			ID: "backups", Title: i18n.T(ctx, "backup.section"), Destinations: dests, AddURL: base + "/backups",
			OrgID: o.ID, ReturnURL: base + "#backups", Admin: true, Big: true,
		}
		backups, err := s.q.ListBackupsByLogicalDB(ctx, ld.ID)
		if err != nil {
			logFrom(r).Error("logicalDatabaseDetail: list backups", "err", err, "ldb_id", ld.ID)
		}
		for _, b := range backups {
			id := base + "/backups/" + strconv.FormatInt(b.ID, 10)
			c.Backup.Configs = append(c.Backup.Configs, s.backupConfigPolicy(r, "database", o.ID, templates.BackupConfig{
				ID: b.ID, Storage: destNameOf(dests, b.DestinationID), Schedule: b.Schedule, Retention: b.Retention, Enabled: b.Enabled,
				LastRun: b.LastRunAt.Time, Ran: b.LastRunAt.Valid, LastStatus: b.LastStatus, LastError: b.LastError,
				RunURL: id + "/run", ToggleURL: id + "/toggle", DeleteURL: id + "/delete", ObjectsURL: id + "/objects",
			}))
		}
	}
	render(w, r, http.StatusOK, templates.DatabaseDetail(c))
}

func (s *Server) deleteLogicalDatabase(w http.ResponseWriter, r *http.Request) {
	o, _, ok := s.loadOrg(w, r)
	if !ok {
		return
	}
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	e, ok := s.loadEnvironment(w, r, p.ID)
	if !ok {
		return
	}
	ld, ok := s.loadLogicalDB(w, r)
	if !ok {
		return
	}
	// Coordinate the physical DROP and row deletion with clone publication.
	key := oplock.CloneProject(p.ID)
	if !oplock.TryAcquire(key) {
		s.flashErrT(w, r, "clone.busy")
		return
	}
	defer oplock.Release(key)
	// Like a bucket, a database an app is linked to is not deleted under it:
	// the link would vanish with it and the app lose its variable at the
	// next deploy. Link creation holds the same lock, so none can commit
	// between this check and the drop.
	ldKey := oplock.LogicalDB(ld.ID)
	if err := oplock.Acquire(r.Context(), ldKey); err != nil {
		return
	}
	defer oplock.Release(ldKey)
	ldID := ld.ID
	linked, err := s.q.ListDBLinkAppNamesByLogicalDatabase(r.Context(), &ldID)
	if err != nil {
		logFrom(r).Error("deleteLogicalDatabase: list links", "err", err, "ldb_id", ld.ID)
		s.flashErrT(w, r, "flash.err.internal")
		return
	}
	if len(linked) > 0 {
		s.flashErr(w, r, i18n.Tf(r.Context(), "flash.err.ldb_linked", strings.Join(linked, ", ")))
		return
	}
	inst, err := s.q.GetDBInstance(r.Context(), ld.InstanceID)
	if err != nil {
		logFrom(r).Error("deleteLogicalDatabase: instance missing", "err", err, "ldb_id", ld.ID)
		s.flashErrT(w, r, "flash.err.internal")
		return
	}
	instPW, derr := secret.Dec(inst.SuperuserPassword)
	if derr != nil {
		logFrom(r).Error("deleteLogicalDatabase: instance password undecryptable", "err", derr, "instance_id", inst.ID)
		s.flashErrT(w, r, "flash.err.secret_undecryptable")
		return
	}
	di := dbservice.Instance{AppName: inst.AppName, Superuser: inst.Superuser, SuperuserPassword: instPW}
	if !s.dbsvc.InstanceRunning(r.Context(), di) {
		s.flashErrT(w, r, "flash.err.ldb_instance_down")
		return
	}
	// Once the drop starts, the request going away must not split it from the
	// row delete: a row left for a dropped database would accept new links.
	dctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
	defer cancel()
	if err := s.dbsvc.DropLogicalDB(dctx, di, dbservice.LogicalDB{DBName: ld.DbName, Username: ld.Username}); err != nil {
		logFrom(r).Error("deleteLogicalDatabase: drop failed", "err", err, "ldb_id", ld.ID)
		s.flashErrErr(w, r, "flash.err.delete_database", err)
		return
	}
	if err := s.q.DeleteLogicalDatabase(dctx, ld.ID); err != nil {
		logFrom(r).Error("deleteLogicalDatabase: row delete failed", "err", err, "ldb_id", ld.ID)
		s.flashErrT(w, r, "flash.err.delete_database")
		return
	}
	s.reloadBackupSchedules() // its backups cascade-deleted with the row
	logFrom(r).Info("logical database deleted", "ldb_id", ld.ID, "db_name", ld.DbName)
	s.flashOK(w, r, "flash.ok.db_deleted")
	http.Redirect(w, r, envURL(o.ID, p.ID, e.ID)+"/databases", http.StatusSeeOther)
}

func genPassword() (string, error) {
	t, err := auth.NewToken()
	if err != nil {
		return "", err
	}
	if len(t) < 16 {
		return "", fmt.Errorf("generated password too short")
	}
	return t[:16], nil
}

// connStatsTimeout bounds the connection-stats read on the database page.
const connStatsTimeout = 5 * time.Second
