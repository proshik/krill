package cli

import (
	"fmt"
	"strconv"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/spf13/cobra"
)

const releaseHeadFlag = "expected-latest-deployment-id"

func releaseHead(cmd *cobra.Command) (int64, error) {
	latest, err := cmd.Flags().GetInt64(releaseHeadFlag)
	if err != nil {
		return 0, &client.UsageError{Err: err}
	}
	if !cmd.Flags().Changed(releaseHeadFlag) || latest < 0 {
		return 0, &client.UsageError{Err: fmt.Errorf("--%s requires the newest deployment attempt ID (0 for empty history)", releaseHeadFlag)}
	}
	return latest, nil
}

func newApplySettingsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "apply-settings APP",
		Short: "Apply saved app settings on the current pinned image, without pulling a tag or building",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			latest, err := releaseHead(cmd)
			if err != nil {
				return err
			}
			s, err := connect(false)
			if err != nil {
				return err
			}
			ref, err := s.appRef(args)
			if err != nil {
				return err
			}
			res, err := s.api.ApplySettings(cmd.Context(), ref, latest)
			if err != nil {
				return err
			}
			if g.asJSON {
				return printJSON(res)
			}
			fmt.Printf("Apply settings for %s queued as #%d. Follow with `krill-cli deployment %d --watch`.\n", ref, res.DeploymentID, res.DeploymentID)
			return nil
		},
	}
	cmd.Flags().Int64(releaseHeadFlag, 0, "newest deployment attempt ID from history (0 if empty); keep unchanged on retry")
	return cmd
}

func newRollbackCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rollback APP DEPLOYMENT_ID",
		Short: "Roll out a historical image and runtime, not volume or database state",
		Args:  usageArgs(cobra.ExactArgs(2)),
		RunE: func(cmd *cobra.Command, args []string) error {
			latest, err := releaseHead(cmd)
			if err != nil {
				return err
			}
			source, err := strconv.ParseInt(args[1], 10, 64)
			if err != nil || source <= 0 {
				return &client.UsageError{Err: fmt.Errorf("DEPLOYMENT_ID must be a positive integer")}
			}
			s, err := connect(false)
			if err != nil {
				return err
			}
			ref, err := s.appRef(args[:1])
			if err != nil {
				return err
			}
			res, err := s.api.Rollback(cmd.Context(), ref, source, latest)
			if err != nil {
				return err
			}
			if g.asJSON {
				return printJSON(res)
			}
			fmt.Printf("Rollback of %s to #%d queued as #%d. %s\nFollow with `krill-cli deployment %d --watch`.\n", ref, res.SourceDeploymentID, res.DeploymentID, res.Scope, res.DeploymentID)
			return nil
		},
	}
	cmd.Flags().Int64(releaseHeadFlag, 0, "newest deployment attempt ID from history; keep unchanged on retry")
	return cmd
}
