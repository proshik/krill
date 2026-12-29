package cli

import (
	"encoding/json"
	"errors"
	"strconv"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
	"github.com/spf13/cobra"
)

func systemsReadCommand(use, description, action string) *cobra.Command {
	var projects []string
	count := 1
	if action == "topology" {
		count = 0
	}
	cmd := &cobra.Command{Use: use, Short: description, Args: usageArgs(cobra.ExactArgs(count)), RunE: func(cmd *cobra.Command, args []string) error {
		var id int64
		var err error
		if action == "topology" {
			switch len(projects) {
			case 0:
			case 1:
				id, err = systemsID(projects[0])
				if err != nil {
					return usageErr(errors.New("--project-id requires a positive decimal ID"))
				}
			default:
				return usageErr(errors.New("--project-id may be specified only once"))
			}
		} else {
			id, err = systemsID(args[0])
			if err != nil {
				return err
			}
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		var out json.RawMessage
		switch action {
		case "schema":
			out, err = s.api.EnvironmentSchema(cmd.Context(), id)
		case "systems":
			out, err = s.api.EnvironmentSystems(cmd.Context(), id)
		case "topology":
			out, err = s.api.OrganizationTopology(cmd.Context(), id)
		}
		if err != nil {
			return err
		}
		return printJSON(out)
	}}
	if action == "topology" {
		cmd.Flags().StringArrayVar(&projects, "project-id", nil, "limit the topology to one project ID")
	}
	return cmd
}

func systemsID(raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 || raw[0] == '+' {
		return 0, usageErr(errors.New("expected a positive resource ID"))
	}
	return id, nil
}

func systemsWriteCommand(use, description, action string, count int) *cobra.Command {
	var revision string
	var confirm bool
	cmd := &cobra.Command{Use: use, Short: description, Args: usageArgs(cobra.ExactArgs(count)), RunE: func(cmd *cobra.Command, args []string) error {
		if revision == "" {
			return usageErr(errors.New("--expected-revision is required; read systems first"))
		}
		if action == "delete" && !confirm {
			return usageErr(errors.New("--confirm is required to delete a system"))
		}
		env, err := systemsID(args[0])
		if err != nil {
			return err
		}
		in := client.SystemChange{EnvironmentID: env, Revision: revision, Confirm: confirm}
		if action == "create" {
			in.Name = args[1]
		} else {
			in.SystemID, err = systemsID(args[1])
			if err != nil {
				return err
			}
		}
		switch action {
		case "rename":
			in.Name = args[2]
		case "add", "remove", "move":
			in.ApplicationID, err = systemsID(args[2])
			if err != nil {
				return err
			}
			if action == "move" {
				in.SourceSystemID, err = systemsID(args[3])
				if err != nil {
					return err
				}
			}
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		out, err := s.api.ChangeSystem(cmd.Context(), action, in)
		if errors.Is(err, client.ErrSystemChangeUnknown) {
			return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: err}
		}
		if err != nil {
			return err
		}
		return printJSON(out)
	}}
	cmd.Flags().StringVar(&revision, "expected-revision", "", "grouping revision returned by systems")
	if action == "delete" {
		cmd.Flags().BoolVar(&confirm, "confirm", false, "delete only the group and its memberships")
	}
	return cmd
}

func addSystemsCommands(root *cobra.Command) {
	root.AddCommand(
		systemsReadCommand("environment-schema ENV_ID", "Read an environment's dependency graph", "schema"),
		systemsReadCommand("systems ENV_ID", "Read system memberships and revision", "systems"),
		systemsReadCommand("topology", "Read the organization topology", "topology"),
		systemsWriteCommand("create-system ENV_ID NAME", "Create an empty group", "create", 2),
		systemsWriteCommand("rename-system ENV_ID SYSTEM_ID NAME", "Rename a group", "rename", 3),
		systemsWriteCommand("add-system-app ENV_ID SYSTEM_ID APP_ID", "Add an ungrouped app", "add", 3),
		systemsWriteCommand("remove-system-app ENV_ID SYSTEM_ID APP_ID", "Remove membership from a group", "remove", 3),
		systemsWriteCommand("move-system-app ENV_ID DESTINATION_ID APP_ID SOURCE_ID", "Move an app between groups", "move", 4),
		systemsWriteCommand("delete-system ENV_ID SYSTEM_ID", "Delete a group, keeping its apps and resources", "delete", 2),
	)
}
