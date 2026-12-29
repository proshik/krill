package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/envtext"
)

type TopologyProject struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}
type TopologyEnvironment struct {
	TopologyProject
	ProjectID int64 `json:"project_id"`
}
type TopologyGroup struct {
	SystemGroup
	EnvironmentID int64 `json:"environment_id"`
}
type TopologyPlacement struct {
	Actual  ActualPlacement  `json:"actual"`
	Desired DesiredPlacement `json:"desired"`
}
type ActualPlacement struct {
	Known bool     `json:"known"`
	Nodes []string `json:"nodes"`
}
type DesiredPlacement struct {
	Mode   string   `json:"mode"`
	Nodes  []string `json:"nodes"`
	Target string   `json:"target,omitempty"`
}
type TopologyApp struct {
	TopologyProject
	EnvironmentID int64             `json:"environment_id"`
	Placement     TopologyPlacement `json:"placement"`
}
type TopologyServer struct {
	TopologyProject
	Engine    string            `json:"engine"`
	Placement TopologyPlacement `json:"placement"`
}
type TopologyResource struct {
	TopologyProject
	EnvironmentID int64 `json:"environment_id"`
	InstanceID    int64 `json:"instance_id"`
}
type TopologyLink struct {
	ApplicationID int64  `json:"application_id"`
	TargetKind    string `json:"target_kind"`
	TargetID      int64  `json:"target_id"`
	Detected      bool   `json:"detected"`
}
type SystemsGraph struct {
	Projects     []TopologyProject     `json:"projects"`
	Environments []TopologyEnvironment `json:"environments"`
	Groups       []TopologyGroup       `json:"groups"`
	Applications []TopologyApp         `json:"applications"`
	Servers      []TopologyServer      `json:"servers"`
	Databases    []TopologyResource    `json:"databases"`
	Buckets      []TopologyResource    `json:"buckets"`
	Links        []TopologyLink        `json:"links"`
}

type graphSnapshot struct {
	Projects     []TopologyProject
	Environments []TopologyEnvironment
	Groups       []TopologyGroup
	Applications []struct {
		TopologyProject
		EnvironmentID  int64  `json:"environment_id"`
		EnvText        string `json:"env_text"`
		PlacementMode  string `json:"placement_mode"`
		PlacementNodes string `json:"placement_nodes"`
	}
	Servers []struct {
		TopologyProject
		Engine       string
		AppName      string `json:"app_name"`
		NodeHostname string `json:"node_hostname"`
	}
	Databases []struct {
		TopologyResource
		DBName string `json:"db_name"`
	}
	Buckets []TopologyResource
	DBLinks []struct {
		ApplicationID int64 `json:"application_id"`
		LogicalID     int64 `json:"logical_database_id"`
		InstanceID    int64 `json:"instance_id"`
	} `json:"db_links"`
	BucketLinks []struct {
		ApplicationID int64 `json:"application_id"`
		BucketID      int64 `json:"bucket_id"`
	} `json:"bucket_links"`
}

func (s *Service) EnvironmentGraph(ctx context.Context, id Identity, envID int64) (SystemsGraph, error) {
	if err := CheckSystemsAccess(id, "schema"); err != nil {
		return SystemsGraph{}, err
	}
	if envID <= 0 {
		return SystemsGraph{}, Invalid("positive environment_id required")
	}
	return s.systemGraph(ctx, id.OrgID, envID, 0)
}

func (s *Service) OrganizationTopology(ctx context.Context, id Identity, projectID int64) (SystemsGraph, error) {
	if err := CheckSystemsAccess(id, "topology"); err != nil {
		return SystemsGraph{}, err
	}
	if projectID < 0 {
		return SystemsGraph{}, Invalid("invalid project_id")
	}
	return s.systemGraph(ctx, id.OrgID, 0, projectID)
}

func (s *Service) systemGraph(ctx context.Context, orgID, envID, projectID int64) (SystemsGraph, error) {
	raw, err := s.q.AgentTopology(ctx, db.AgentTopologyParams{OrgID: orgID, EnvironmentFilter: envID, ProjectFilter: projectID})
	if err != nil {
		return SystemsGraph{}, systemsError(err)
	}
	var snap graphSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return SystemsGraph{}, systemsError(err)
	}
	out := SystemsGraph{Projects: snap.Projects, Environments: snap.Environments, Groups: snap.Groups, Buckets: snap.Buckets,
		Applications: make([]TopologyApp, 0, len(snap.Applications)), Servers: []TopologyServer{}, Databases: make([]TopologyResource, 0, len(snap.Databases)), Links: []TopologyLink{}}

	visibleServers := map[int64]bool{}
	candidates := make(map[string]topologyServerTarget, len(snap.Servers))
	for _, sv := range snap.Servers {
		candidates[sv.AppName] = topologyServerTarget{sv.ID, sv.Engine}
	}
	logicalIDs := make(map[topologyDBTarget]int64, len(snap.Databases))
	for _, d := range snap.Databases {
		visibleServers[d.InstanceID] = true
		out.Databases = append(out.Databases, d.TopologyResource)
		logicalIDs[topologyDBTarget{d.InstanceID, d.DBName}] = d.ID
	}
	for _, b := range snap.Buckets {
		visibleServers[b.InstanceID] = true
	}
	type edge struct {
		app    int64
		kind   string
		target int64
	}
	edges := map[edge]bool{}
	for _, l := range snap.DBLinks {
		if l.LogicalID != 0 {
			edges[edge{l.ApplicationID, "database", l.LogicalID}] = false
		} else {
			edges[edge{l.ApplicationID, "server", l.InstanceID}] = false
			visibleServers[l.InstanceID] = true
		}
	}
	for _, l := range snap.BucketLinks {
		edges[edge{l.ApplicationID, "bucket", l.BucketID}] = false
	}
	for _, a := range snap.Applications {
		env, _ := envtext.Map(a.EnvText)
		for _, value := range env {
			kind, target := topologyDSNTarget(value, candidates, logicalIDs)
			if target == 0 {
				continue
			}
			if kind == "server" {
				visibleServers[target] = true
			}
			e := edge{a.ID, kind, target}
			if _, exists := edges[e]; !exists {
				edges[e] = true
			}
		}
	}
	for e, detected := range edges {
		out.Links = append(out.Links, TopologyLink{e.app, e.kind, e.target, detected})
	}
	sort.Slice(out.Links, func(i, j int) bool {
		a, b := out.Links[i], out.Links[j]
		if a.ApplicationID != b.ApplicationID {
			return a.ApplicationID < b.ApplicationID
		}
		if a.TargetKind != b.TargetKind {
			return a.TargetKind < b.TargetKind
		}
		return a.TargetID < b.TargetID
	})
	full := envID == 0 && projectID == 0
	needHostnames := false
	for _, sv := range snap.Servers {
		if (full || visibleServers[sv.ID]) && sv.NodeHostname != "" {
			needHostnames = true
			break
		}
	}
	liveCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	byHost := map[string]string{}
	if needHostnames && s.engine != nil {
		if nodes, err := s.engine.Nodes(liveCtx); err == nil {
			for _, n := range nodes {
				byHost[n.Hostname] = n.ID
			}
		}
	}
	for _, a := range snap.Applications {
		out.Applications = append(out.Applications, TopologyApp{a.TopologyProject, a.EnvironmentID,
			s.topologyPlacement(liveCtx, orgID, docker.ServiceName(a.ID), a.PlacementMode, strings.Split(a.PlacementNodes, ","))})
	}
	for _, sv := range snap.Servers {
		if !full && !visibleServers[sv.ID] {
			continue
		}
		mode, target := "default", ""
		if sv.NodeHostname != "" {
			mode = "pin"
			target = topologyNodeAlias(orgID, "hostname:"+sv.NodeHostname)
		}
		placement := s.topologyPlacement(liveCtx, orgID, sv.AppName, mode, []string{byHost[sv.NodeHostname]})
		placement.Desired.Target = target
		out.Servers = append(out.Servers, TopologyServer{sv.TopologyProject, sv.Engine, placement})
	}
	return out, nil
}

type topologyServerTarget struct {
	id     int64
	engine string
}

type topologyDBTarget struct {
	server int64
	name   string
}

func topologyDSNTarget(value string, servers map[string]topologyServerTarget, databases map[topologyDBTarget]int64) (string, int64) {
	u, err := url.Parse(value)
	if err != nil || u.Host == "" {
		return "", 0
	}
	s, ok := servers[u.Hostname()]
	if !ok {
		return "", 0
	}
	port := u.Port()
	switch u.Scheme {
	case "postgres", "postgresql":
		if s.engine != "postgres" || (port != "" && port != "5432") || u.Path == "" {
			return "", 0
		}
		params, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			return "", 0
		}
		for _, key := range []string{"host", "hostaddr", "port", "dbname", "database", "service"} {
			if params.Has(key) {
				return "", 0
			}
		}
		return "database", databases[topologyDBTarget{s.id, strings.TrimPrefix(u.Path, "/")}]
	case "redis", "rediss":
		switch s.engine {
		case "redis", "valkey", "dragonfly":
			if port == "" || port == "6379" {
				return "server", s.id
			}
		}
	}
	return "", 0
}

func topologyNodeAlias(orgID int64, key string) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("krill-node-v1:%d:%s", orgID, key)))
	return fmt.Sprintf("node-%x", digest[:16])
}

func (s *Service) topologyPlacement(ctx context.Context, orgID int64, service, mode string, desired []string) TopologyPlacement {
	alias := func(id string) string { return topologyNodeAlias(orgID, "id:"+id) }
	out := TopologyPlacement{Actual: ActualPlacement{Nodes: []string{}}, Desired: DesiredPlacement{Mode: mode, Nodes: []string{}}}
	for _, id := range desired {
		if id = strings.TrimSpace(id); id != "" {
			out.Desired.Nodes = append(out.Desired.Nodes, alias(id))
		}
	}
	sort.Strings(out.Desired.Nodes)
	h, ok := s.engine.(docker.TaskHistory)
	if !ok || ctx.Err() != nil {
		return out
	}
	const maxTasks = 10000
	tasks, err := h.ServiceTaskHistory(ctx, service, maxTasks)
	if err != nil || len(tasks) >= maxTasks {
		return out
	}
	seen := map[string]bool{}
	for _, t := range tasks {
		if t.State != "running" {
			continue
		}
		if t.NodeID == "" {
			return out
		}
		seen[t.NodeID] = true
	}
	out.Actual.Known = true
	for id := range seen {
		out.Actual.Nodes = append(out.Actual.Nodes, alias(id))
	}
	sort.Strings(out.Actual.Nodes)
	return out
}
