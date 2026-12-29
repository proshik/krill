package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
	"github.com/spf13/cobra"
)

func workspaceReadCommand(search bool) *cobra.Command {
	use, short, count := "workspace", "Read the organization workspace catalog", 0
	if search {
		use, short, count = "workspace-search QUERY", "Search resource names in the organization workspace", 1
	}
	var projects []string
	cmd := &cobra.Command{Use: use, Short: short, Args: usageArgs(cobra.ExactArgs(count)), RunE: func(cmd *cobra.Command, args []string) error {
		var project int64
		switch len(projects) {
		case 0:
		case 1:
			var err error
			project, err = systemsID(projects[0])
			if err != nil {
				return err
			}
		default:
			return usageErr(errors.New("--project-id may be specified only once"))
		}
		if search && (!utf8.ValidString(args[0]) || len(args[0]) > 512) {
			return usageErr(errors.New("invalid workspace search term"))
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		if search {
			out, err := s.api.SearchWorkspace(cmd.Context(), args[0], project)
			if err != nil {
				return err
			}
			return printJSON(out)
		}
		out, err := s.api.WorkspaceCatalog(cmd.Context(), project)
		if err != nil {
			return err
		}
		return printJSON(out)
	}}
	cmd.Flags().StringArrayVar(&projects, "project-id", nil, "limit to one project ID")
	return cmd
}

func workspaceWriteCommand(use, short, action string) *cobra.Command {
	var descriptionFiles, revisions []string
	count := 2
	if action == "project" {
		count = 1
	}
	cmd := &cobra.Command{Use: use, Short: short, Args: usageArgs(cobra.ExactArgs(count)), RunE: func(cmd *cobra.Command, args []string) error {
		name := args[count-1]
		if !utf8.ValidString(name) || strings.TrimSpace(name) == "" || strings.ContainsRune(name, 0) {
			return usageErr(errors.New("invalid workspace name"))
		}
		var project int64
		var revision, description string
		var err error
		if action == "project" {
			if len(descriptionFiles) > 1 {
				return usageErr(errors.New("--description-file may be specified only once"))
			}
			if len(descriptionFiles) == 1 {
				description, err = readWorkspaceDescription(cmd.Context(), cmd.InOrStdin(), descriptionFiles[0])
				if err != nil {
					return err
				}
			}
		} else {
			project, err = systemsID(args[0])
			if err != nil {
				return err
			}
			if len(revisions) != 1 || !client.ValidWorkspaceRevision(revisions[0]) {
				return usageErr(errors.New("specify --expected-revision once with the project revision from workspace"))
			}
			revision = revisions[0]
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		var out client.WorkspaceChange
		switch action {
		case "project":
			if err := cmd.Context().Err(); err != nil {
				return err
			}
			out, err = s.api.CreateWorkspaceProject(cmd.Context(), name, description)
		case "environment":
			out, err = s.api.CreateWorkspaceEnvironment(cmd.Context(), project, name, revision)
		case "rename":
			out, err = s.api.RenameWorkspaceProject(cmd.Context(), project, name, revision)
		}
		if errors.Is(err, client.ErrWorkspaceChangeUnknown) {
			return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: err}
		}
		if err != nil {
			return err
		}
		return printJSON(out)
	}}
	if action == "project" {
		cmd.Flags().StringArrayVar(&descriptionFiles, "description-file", nil, "read a project description from a file or - for stdin")
	} else {
		cmd.Flags().StringArrayVar(&revisions, "expected-revision", nil, "project revision returned by workspace")
	}
	return cmd
}

func readWorkspaceDescription(ctx context.Context, r io.Reader, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	type result struct {
		description string
		err         error
	}
	// Inherited stdin can block without supporting deadlines. Stop waiting for it on cancel.
	input := make(chan result, 1)
	go func() {
		description, err := readWorkspaceDescriptionInput(ctx, r, path)
		input <- result{description, err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-input:
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return res.description, res.err
	}
}

func readWorkspaceDescriptionInput(ctx context.Context, r io.Reader, path string) (string, error) {
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return "", usageErr(errors.New("cannot open the project description file"))
		}
		defer f.Close()
		defer context.AfterFunc(ctx, func() { _ = f.Close() })()
		r = f
	}
	data, err := io.ReadAll(io.LimitReader(r, client.RuntimeBodyLimit+1))
	if err != nil || len(data) > client.RuntimeBodyLimit || !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		return "", usageErr(errors.New("expected a bounded UTF-8 project description without NUL"))
	}
	return string(data), nil
}
