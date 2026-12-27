package server

import (
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/web/i18n"
	"github.com/proshik/krill/internal/web/templates"
)

// paletteMax caps each group of the palette's results.
const paletteMax = 8

// likeEscaper makes a search term literal inside an ILIKE pattern.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// orgSearch answers the command palette: the organization's projects,
// environments, apps, databases, buckets, servers and the pages the viewer
// may open, filtered by ?q=. With ?env= (an environment of this
// organization) that environment's actions come first. Everything is read
// through the organization's own index, so nothing of another tenant can
// appear; instance-wide pages are offered to instance operators only.
func (s *Server) orgSearch(w http.ResponseWriter, r *http.Request) {
	o, role, ok := s.loadOrg(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	match := func(parts ...string) bool {
		if q == "" {
			return true
		}
		for _, p := range parts {
			if strings.Contains(strings.ToLower(p), q) {
				return true
			}
		}
		return false
	}
	ix, err := s.loadOrgIndex(ctx, o.ID)
	if err != nil {
		logFrom(r).Error("orgSearch: org index", "err", err, "org_id", o.ID)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	base := "/orgs/" + strconv.FormatInt(o.ID, 10)
	admin := isAdminRole(role)
	var groups []templates.PaletteGroup
	add := func(g templates.PaletteGroup) {
		if len(g.Items) > paletteMax {
			g.Items = g.Items[:paletteMax]
		}
		if len(g.Items) > 0 {
			groups = append(groups, g)
		}
	}
	// The apps to show are picked first, capped, and only they are looked up
	// in Swarm for their live status (nothing is, when none is shown).
	byName := func(ids []int64) {
		sort.SliceStable(ids, func(i, j int) bool { return ix.appByID[ids[i]].Name < ix.appByID[ids[j]].Name })
	}
	var actions []templates.PaletteItem
	var envID int64 = -1
	var envApps, orgApps []int64
	if id, err := strconv.ParseInt(r.URL.Query().Get("env"), 10, 64); err == nil {
		if _, ok := ix.envs[id]; ok {
			envID = id
			envBase := ix.envURL(envID)
			if admin {
				for _, it := range []templates.PaletteItem{
					{Label: i18n.T(ctx, "project.new_app"), Href: envBase + "?new=app", Glyph: "i-plus"},
					{Label: i18n.T(ctx, "db.new"), Href: envBase + "/databases?new=database", Glyph: "i-plus"},
					{Label: i18n.T(ctx, "bucket.new"), Href: envBase + "/databases?new=bucket", Glyph: "i-plus"},
				} {
					if match(it.Label) {
						actions = append(actions, it)
					}
				}
			}
			for _, a := range ix.apps {
				if a.EnvironmentID == id && match(a.Name) {
					envApps = append(envApps, a.ID)
				}
			}
			byName(envApps)
			envApps = envApps[:min(len(envApps), paletteMax-len(actions))]
		}
	}
	if q != "" {
		for _, a := range ix.apps {
			if !slices.Contains(envApps, a.ID) && match(a.Name, ix.envLabel(a.EnvironmentID)) {
				orgApps = append(orgApps, a.ID)
			}
		}
		byName(orgApps)
		orgApps = orgApps[:min(len(orgApps), paletteMax)]
	}
	var shown []indexApp
	for _, id := range slices.Concat(envApps, orgApps) {
		shown = append(shown, ix.appByID[id])
	}
	s.liveIndexStatuses(ctx, shown)
	live := map[int64]indexApp{}
	for _, a := range shown {
		live[a.ID] = a
	}
	appItem := func(appID int64) templates.PaletteItem {
		a := live[appID]
		it := templates.PaletteItem{Label: a.Name, Sub: ix.envLabel(a.EnvironmentID), Href: ix.appURL(a), Glyph: "i-app"}
		if kind, text := templates.AppState(ctx, a.Status); kind == "err" || kind == "warn" {
			it.StateKind, it.StateText = kind, text
		}
		return it
	}

	// The environment the palette was opened in.
	if envID >= 0 {
		g := templates.PaletteGroup{Title: ix.envLabel(envID), Items: actions}
		for _, id := range envApps {
			g.Items = append(g.Items, appItem(id))
		}
		add(g)
	}

	// Apps of the whole organization.
	if len(orgApps) > 0 {
		g := templates.PaletteGroup{Title: i18n.T(ctx, "palette.apps")}
		for _, id := range orgApps {
			g.Items = append(g.Items, appItem(id))
		}
		add(g)
	}

	// Databases, buckets and servers: one organization-wide query each,
	// matched and capped in SQL, and a group each, so many matching databases
	// cannot push a bucket or a server out of the results.
	if q != "" {
		g := templates.PaletteGroup{Title: i18n.T(ctx, "palette.databases")}
		pattern := "%" + likeEscaper.Replace(q) + "%"
		ldbs, err := s.q.SearchLogicalDatabasesByOrg(ctx, db.SearchLogicalDatabasesByOrgParams{OrganizationID: o.ID, Pattern: pattern, MaxRows: paletteMax})
		if err != nil {
			logFrom(r).Error("orgSearch: databases", "err", err, "org_id", o.ID)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		for _, l := range ldbs {
			if _, ok := ix.envs[l.EnvironmentID]; ok {
				g.Items = append(g.Items, templates.PaletteItem{Label: l.Name, Sub: ix.envLabel(l.EnvironmentID), Href: ix.envURL(l.EnvironmentID) + "/databases/" + strconv.FormatInt(l.ID, 10), Glyph: "i-pg"})
			}
		}
		bs, err := s.q.SearchS3BucketsByOrg(ctx, db.SearchS3BucketsByOrgParams{OrganizationID: o.ID, Pattern: pattern, MaxRows: paletteMax})
		if err != nil {
			logFrom(r).Error("orgSearch: buckets", "err", err, "org_id", o.ID)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		add(g)
		g = templates.PaletteGroup{Title: i18n.T(ctx, "palette.buckets")}
		for _, b := range bs {
			if _, ok := ix.envs[b.EnvironmentID]; ok {
				g.Items = append(g.Items, templates.PaletteItem{Label: b.Name, Sub: ix.envLabel(b.EnvironmentID), Href: ix.envURL(b.EnvironmentID) + "/buckets/" + strconv.FormatInt(b.ID, 10), Glyph: "i-bucket"})
			}
		}
		add(g)
		g = templates.PaletteGroup{Title: i18n.T(ctx, "palette.systems")}
		syss, err := s.q.SearchSystemsByOrg(ctx, db.SearchSystemsByOrgParams{OrganizationID: o.ID, Pattern: pattern, MaxRows: paletteMax})
		if err != nil {
			logFrom(r).Error("orgSearch: systems", "err", err, "org_id", o.ID)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		for _, sy := range syss {
			if _, ok := ix.envs[sy.EnvironmentID]; ok {
				g.Items = append(g.Items, templates.PaletteItem{Label: sy.Name, Sub: ix.envLabel(sy.EnvironmentID), Href: ix.envURL(sy.EnvironmentID) + "#system-" + strconv.FormatInt(sy.ID, 10), Glyph: "i-app"})
			}
		}
		add(g)
		g = templates.PaletteGroup{Title: i18n.T(ctx, "nav.dbservers")}
		insts, err := s.q.ListDBInstancesByOrg(ctx, o.ID)
		if err != nil {
			logFrom(r).Error("orgSearch: database servers", "err", err, "org_id", o.ID)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		for _, in := range insts {
			if match(in.Name, in.Engine) {
				g.Items = append(g.Items, templates.PaletteItem{Label: in.Name, Sub: i18n.Tf(ctx, "canvas.server", engineLabel(in.Engine)), Href: base + "/db-servers/" + strconv.FormatInt(in.ID, 10), Glyph: engineGlyph(in.Engine)})
			}
		}
		add(g)
	}

	// Projects and environments.
	{
		g := templates.PaletteGroup{Title: i18n.T(ctx, "nav.projects")}
		for _, p := range ix.projects {
			if p.EnvCount == 0 && match(p.Name) {
				g.Items = append(g.Items, templates.PaletteItem{Label: p.Name, Sub: i18n.T(ctx, "project.no_envs"), Href: base + "/projects/" + strconv.FormatInt(p.ID, 10)})
			}
		}
		envs := make([]int64, 0, len(ix.envs))
		for id := range ix.envs {
			envs = append(envs, id)
		}
		sort.Slice(envs, func(i, j int) bool { return ix.envLabel(envs[i]) < ix.envLabel(envs[j]) })
		for _, id := range envs {
			if match(ix.envLabel(id)) {
				g.Items = append(g.Items, templates.PaletteItem{Label: ix.envLabel(id), Href: ix.envURL(id)})
			}
		}
		add(g)
	}

	// Pages.
	g := templates.PaletteGroup{Title: i18n.T(ctx, "palette.go_to")}
	for _, t := range templates.OrgTabs(ctx, o.ID, role) {
		if match(t.Label) {
			g.Items = append(g.Items, templates.PaletteItem{Label: t.Label, Href: t.Href})
		}
	}
	for _, group := range templates.SettingsGroups(ctx, o.ID, role) {
		for _, t := range group.Items {
			if t.Key != "overview" && match(t.Label, i18n.T(ctx, "nav.settings")) {
				g.Items = append(g.Items, templates.PaletteItem{Label: t.Label, Sub: i18n.T(ctx, "nav.settings"), Href: t.Href})
			}
		}
	}
	if match(i18n.T(ctx, "nav.logout")) {
		g.Items = append(g.Items, templates.PaletteItem{Label: i18n.T(ctx, "nav.logout"), Logout: true})
	}
	if len(g.Items) > 0 {
		groups = append(groups, g) // not capped: the pages are the palette's map
	}
	render(w, r, http.StatusOK, templates.PaletteResults(groups))
}
