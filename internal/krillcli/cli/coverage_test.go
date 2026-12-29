package cli

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/proshik/krill/internal/testutil/apimatrix"
)

// Read only the CLI column. The server test validates whole rows and their gap owners.
func TestCommandCoverage(t *testing.T) {
	docs, err := apimatrix.Read(os.DirFS("../../.."))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, doc := range docs {
		for _, row := range doc.Rows {
			if row.Cells[5] == "—" {
				continue
			}
			for name := range strings.SplitSeq(strings.Trim(row.Cells[5], "`"), "`, `") {
				want[name] = true
			}
		}
	}
	root := newRoot()
	if diff := commandDrift(root, want); diff != "" {
		t.Fatal(diff)
	}
	t.Run("missing nested command", func(t *testing.T) {
		cmd, _, err := root.Find([]string{"link", "ingress", "return"})
		if err != nil {
			t.Fatal(err)
		}
		cmd.Parent().RemoveCommand(cmd)
		if diff := commandDrift(root, want); diff != "missing CLI: link ingress return" {
			t.Fatalf("wrong drift after removal: %q", diff)
		}
	})
}

func commandDrift(root *cobra.Command, want map[string]bool) string {
	var diff []string
	seen := map[string]bool{}
	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		// env, context and backups have actions of their own as well as children.
		if cmd.Runnable() {
			name := strings.TrimPrefix(cmd.CommandPath(), root.Name()+" ")
			for _, alias := range cmd.Aliases {
				name += "=" + alias
			}
			if !want[name] || seen[name] {
				diff = append(diff, "unexpected CLI: "+name)
			}
			seen[name] = true
		}
		for _, child := range cmd.Commands() {
			walk(child)
		}
	}
	walk(root)
	for name := range want {
		if !seen[name] {
			diff = append(diff, "missing CLI: "+name)
		}
	}
	slices.Sort(diff)
	return strings.Join(diff, "\n")
}
