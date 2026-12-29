package apimatrix

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestFragmentInventory(t *testing.T) {
	const link = "- [Data](agent-api/data.md)"
	const row = "| Read | — | `GET /data` | — | — | read | S | Exception: test |"
	const panel = "| Login | `GET /login` | — | — | — | — | SF | Exception: cookie |"
	for _, tc := range []struct{ index, body, want string }{
		{link, row, ""},
		{link + "\n  " + panel, row, "index"},
		{link, panel + "\n" + panel, "duplicate action"},
		{link, panel + "\n" + strings.Replace(panel, "Login", "Sign in", 1), "duplicate entry"},
		{link + "\n- [Other](agent-api/other.md)", row, "other.md"},
		{"", row, "data.md"},
		{"`" + link + "`", row, "data.md"},
		{link + "\n" + link, row, "duplicate"},
		{link, "| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |", "empty"},
	} {
		files := fstest.MapFS{
			"docs/internals/agent-api-coverage.md": {Data: []byte(tc.index)},
			"docs/internals/agent-api/data.md":     {Data: []byte(tc.body)},
		}
		docs, err := Read(files)
		if tc.want == "" {
			if err != nil || len(docs) != 2 || docs[1].Path != "docs/internals/agent-api/data.md" || docs[1].Text != row {
				t.Fatalf("missing linked action: %v, %v", docs, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("index %q: want %q, got %v", tc.index, tc.want, err)
		}
	}
}
