package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

func newRemoteDeployCmd() *cobra.Command {
	var tag string
	cmd := &cobra.Command{
		Use:   "remote-deploy APP [--tag TAG]",
		Short: "Queue a deploy of the saved source on stock Krill",
		Long: `Pass an application ID or exact project/environment/app path.
Krill deploys the saved image or builds the saved Dockerfile with cache.
No local project, Git, Docker or push is needed. The result is admission only;
follow the returned ID with krill-cli deployment ID --watch.`,
		Args: usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := connect(false)
			if err != nil {
				return err
			}
			accepted, err := s.api.RemoteDeploy(cmd.Context(), args[0], tag)
			if err != nil {
				return err
			}
			if g.asJSON {
				return printJSON(accepted)
			}
			printQueuedDeploy(accepted.DeploymentID)
			return nil
		},
	}
	cmd.Flags().Func("tag", "non-empty bare image `TAG`; omit the flag to keep the saved source", func(value string) error {
		if value == "" {
			return fmt.Errorf("tag must not be empty; omit --tag to use the saved source")
		}
		tag = value
		return nil
	})
	return cmd
}

func printQueuedDeploy(id int64) {
	fmt.Printf("Deploy queued as #%d. Use the same context and server for `krill-cli deployment %d --watch`.\n", id, id)
}
