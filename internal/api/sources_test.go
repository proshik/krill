package api

import (
	"encoding/json"
	"strings"
	"testing"

	db "github.com/proshik/krill/internal/database/gen"
)

func TestSourceProjectionNeverEchoesUnsafeLegacyFields(t *testing.T) {
	for _, a := range []db.Application{
		{ID: 1, SourceType: "dockerfile", GitUrl: "https://name:write-canary@git.example.test/repo?key=write-canary#write-canary",
			GitBranch: "main", DockerfilePath: "sub/../write-canary", BuildSecrets: "VALUE=write-canary"},
		{ID: 2, SourceType: "image", Image: "https://write-canary@registry.example.test/team/app", Tag: "bad write-canary"},
	} {
		out := safeAppSource(a)
		b, err := json.Marshal(out)
		if err != nil || !out.Redacted || strings.Contains(string(b), "write-canary") {
			t.Fatalf("unsafe source fields were not redacted for app %d", a.ID)
		}
		if a.ID == 1 && out.GitBranch != "main" {
			t.Fatal("safe branch was not preserved")
		}
	}
}

func TestSourceRequestRequiresExactCoordinates(t *testing.T) {
	rev := strings.Repeat("a", 64)
	prefix := `{"expected_revision":"` + rev + `","source_type":"dockerfile","confirm":true,`
	git := `"git_url":"https://git.example.test/team/app.git","git_branch":"release/v2","dockerfile_path":"sub/Dockerfile"`
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"git", prefix + git + `}`, true},
		{"duplicate", prefix + git + `,"git_br\u0061nch":"other"}`, false},
		{"empty image field", prefix + git + `,"image":""}`, false},
		{"url query", prefix + strings.Replace(git, ".git", ".git?", 1) + `}`, false},
		{"unsafe ref", prefix + strings.Replace(git, "release/v2", "-release", 1) + `}`, false},
		{"no approval", strings.Replace(prefix, "true", "false", 1) + git + `}`, false},
		{"type mismatch", strings.Replace(prefix, "dockerfile", "image", 1) + git + `}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeSource("7", 0, []byte(tc.body), false, false); (err == nil) != tc.valid {
				t.Fatalf("unexpected decode result: %v", err)
			}
		})
	}
}
