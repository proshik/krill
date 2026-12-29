package client_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/selfupdate"
)

// TestResponseTypesMatchTheServer is the safety net for the decision not to
// import internal/api's types directly.
//
// The CLI keeps its own copies so a released binary's wire contract is not
// hostage to a server-side refactor, and so it can hold shapes the server
// type does not (an HTTP status on errors, tolerance for unknown fields).
// The cost of a copy is silent drift: the server renames a field, the CLI
// keeps compiling, and a value quietly decodes as zero. This test converts
// that into a build failure at the moment the server changes.
//
// Note the direction of the import — it appears in a _test file only, so the
// dependency graph of the shipped binary still has no edge from the CLI to
// the server, and `go list -deps` (which ignores test imports) can be used in
// CI to prove it.
func TestResponseTypesMatchTheServer(t *testing.T) {
	pairs := []struct {
		name             string
		cliType, apiType any
	}{
		{"Whoami", client.Whoami{}, api.WhoamiResult{}},
		{"App", client.App{}, api.AppSummary{}},
		{"AppStatus", client.AppStatus{}, api.AppStatus{}},
		{"EnvKey", client.EnvKey{}, api.EnvKey{}},
		{"LogLine", client.LogLine{}, api.LogLine{}},
		{"Deployment", client.Deployment{}, api.DeploymentSummary{}},
		{"DeploymentDetail", client.DeploymentDetail{}, api.DeploymentDetail{}},
		{"Accepted", client.Accepted{}, api.DeployAccepted{}},
		{"ReloadResult", client.ReloadResult{}, api.ReloadResult{}},
		{"LogWaitResult", client.LogWaitResult{}, api.LogWaitResult{}},
		{"AppConfig", client.AppConfig{}, api.AppConfig{}},
		{"RuntimeSaved", client.RuntimeSaved{}, api.RuntimeSaved{}},
		{"Placement", client.Placement{}, api.PlacementResult{}},
		{"BackupInfo", client.BackupInfo{}, api.BackupInfo{}},
		{"BackupStarted", client.BackupStarted{}, api.BackupStarted{}},
		{"DomainStatus", client.DomainStatus{}, api.DomainStatusResult{}},
		{"DomainSettings", client.DomainSettings{}, api.DomainSettingsResult{}},
		{"RollbackAccepted", client.RollbackAccepted{}, api.RollbackAccepted{}},
		{"StateBackupOverview", client.StateBackupOverview{}, api.StateBackupOverview{}},
		{"StateBackupResult", client.StateBackupResult{}, api.StateBackupResult{}},
		{"UpdateStatus", client.UpdateStatus{}, api.UpdateStatus{}},
		{"UpdateOperation", client.UpdateOperation{}, selfupdate.Operation{}},
	}
	for _, p := range pairs {
		t.Run(p.name, func(t *testing.T) {
			cli := jsonTags(reflect.TypeOf(p.cliType))
			srv := jsonTags(reflect.TypeOf(p.apiType))
			for _, field := range srv {
				if !slices.Contains(cli, field) {
					t.Errorf("missing CLI field %s.%s", p.name, field)
				}
			}
			for _, field := range cli {
				if !slices.Contains(srv, field) {
					t.Errorf("unexpected CLI field %s.%s", p.name, field)
				}
			}
		})
	}
}

// jsonTags returns the flattened set of JSON field paths and value kinds,
// following anonymous embedded structs the way encoding/json does — both
// sides use embedding, and a nested-vs-flat mismatch is exactly the kind of
// drift worth catching. Named nested objects (a struct, a pointer to one, a
// slice of them) are followed too and reported as "parent.child", so a field
// renamed inside a task or a domain check is caught like a top-level one.
func jsonTags(t reflect.Type) []string {
	var out []string
	for f := range t.Fields() {
		name, options, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" || !f.IsExported() && !f.Anonymous {
			continue
		}
		inner := f.Type
		var prefix string
		// Optional pointers (notably Whoami.Instance on older servers) do not
		// change the shape of a present value. Arrays do.
		for inner.Kind() == reflect.Pointer || inner.Kind() == reflect.Slice {
			if inner.Kind() == reflect.Slice {
				prefix += "[]"
			}
			inner = inner.Elem()
		}
		if name == "" && f.Anonymous && inner.Kind() == reflect.Struct {
			out = append(out, jsonTags(inner)...)
			continue
		}
		if name == "" {
			name = f.Name
		}
		kind := inner.Kind().String()
		if inner == reflect.TypeFor[time.Time]() {
			kind = "string"
		} else if inner.Kind() == reflect.Struct {
			for _, sub := range jsonTags(inner) {
				out = append(out, name+"."+sub)
			}
		} else if prefix == "" && slices.Contains(strings.Split(options, ","), "string") {
			kind = "quoted(" + kind + ")"
		}
		out = append(out, name+":"+prefix+kind)
	}
	slices.Sort(out)
	return out
}

func TestResponseDriftDetectsNestedChanges(t *testing.T) {
	type before struct {
		Nodes []struct {
			ID int64 `json:"id"`
		} `json:"nodes"`
	}
	type after struct {
		Nodes []struct {
			ID string `json:"id"`
		} `json:"nodes"`
	}
	type quoted struct {
		Nodes []struct {
			ID int64 `json:"id,omitempty,string"`
		} `json:"nodes"`
	}
	for _, changed := range []reflect.Type{reflect.TypeFor[after](), reflect.TypeFor[quoted]()} {
		if slices.Equal(jsonTags(reflect.TypeFor[before]()), jsonTags(changed)) {
			t.Errorf("missed nodes.id changing from a number to a string in %s", changed)
		}
	}
}
