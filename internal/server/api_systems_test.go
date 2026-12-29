package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestSystemsConditionalGrouping(t *testing.T) {
	f, _ := newProvisionServer(t, nil)
	op, _ := dbOperator(t, f)
	h := &linkEnv{h: f.h}
	var start struct {
		Revision string
		Groups   []struct{ ID int64 }
	}
	path := "/environments/" + i64(f.envID) + "/systems"
	decodeInto(t, linkREST(h, f.readTok, "GET", path, ""), &start)
	if start.Revision == "" || start.Groups == nil || len(start.Groups) != 0 {
		t.Fatal("empty grouping must have a revision and empty groups")
	}
	mutation := func(token, action, body string, status int) []byte {
		t.Helper()
		w := linkREST(h, token, "POST", "/systems/"+action, body)
		if w.Code != status {
			t.Fatalf("%s: got %d, want %d: %s", action, w.Code, status, w.Body)
		}
		return w.Body.Bytes()
	}
	body := func(rev, fields string) string {
		return fmt.Sprintf(`{"environment_id":%d,"expected_revision":%q,%s}`, f.envID, rev, fields)
	}
	for _, tok := range []string{f.readTok, f.writeTok, f.provTok} {
		mutation(tok, "create", `{"environment_id":999999}`, http.StatusForbidden)
	}
	type saved struct {
		Revision string
		SystemID int64 `json:"system_id"`
	}
	save := func(action, input string) saved {
		t.Helper()
		var out saved
		if err := json.Unmarshal(mutation(op, action, input, 200), &out); err != nil || out.Revision == "" || out.SystemID == 0 {
			t.Fatalf("invalid receipt: %+v (%v)", out, err)
		}
		return out
	}
	a := save("create", body(start.Revision, `"name":"Alpha"`))
	b := save("create", body(a.Revision, `"name":"Beta"`))
	member := func(systemID int64) string {
		return fmt.Sprintf(`"system_id":%d,"application_id":%d`, systemID, f.appID)
	}
	set := save("add", body(b.Revision, member(a.SystemID)))
	if again := save("add", body(set.Revision, member(a.SystemID))); again != set {
		t.Fatal("repeat changed the revision")
	}
	mutation(op, "add", body(set.Revision, member(b.SystemID)), 409)
	mutation(op, "remove", body(b.Revision, member(a.SystemID)), 409)
	moved := save("move", body(set.Revision, member(b.SystemID)+fmt.Sprintf(`,"source_system_id":%d`, a.SystemID)))
	c := save("create", body(moved.Revision, `"name":"Gamma"`))
	mutation(op, "move", body(c.Revision, member(b.SystemID)+fmt.Sprintf(`,"source_system_id":%d`, c.SystemID)), 409)
	mutation(op, "move", body(c.Revision, member(b.SystemID)+fmt.Sprintf(`,"source_system_id":%d`, a.SystemID)), 409)
	moved.Revision = c.Revision
	mutation(op, "delete", body(moved.Revision, fmt.Sprintf(`"system_id":%d`, b.SystemID)), 400)
	save("delete", body(moved.Revision, fmt.Sprintf(`"system_id":%d,"confirm":true`, b.SystemID)))
	if _, err := f.q.GetApplication(t.Context(), f.appID); err != nil {
		t.Fatal("deleting group deleted application", err)
	}
}
