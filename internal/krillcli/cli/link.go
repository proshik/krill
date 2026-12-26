package cli

import (
	"errors"
	"strconv"

	"github.com/spf13/cobra"
)

func newLinkCmd() *cobra.Command {
	link := &cobra.Command{Use: "link", Short: "Inspect Krill Link (operator)"}
	var serviceID string
	var destination string
	traffic := &cobra.Command{
		Use:   "traffic PEER",
		Short: "Print a relay egress traffic snapshot as JSON",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			var serviceFilter *int64
			var destFilter *string
			if cmd.Flags().Changed("service-id") {
				id, err := strconv.ParseInt(serviceID, 10, 64)
				if err != nil {
					return usageErr(errors.New("--service-id must be a decimal 64-bit integer"))
				}
				serviceFilter = &id
			}
			if cmd.Flags().Changed("destination") {
				destFilter = &destination
			}
			s, err := connect(false)
			if err != nil {
				return err
			}
			out, err := s.api.LinkTraffic(cmd.Context(), args[0], serviceFilter, destFilter)
			if err != nil {
				return err
			}
			return printJSON(out)
		},
	}
	traffic.Flags().StringVar(&serviceID, "service-id", "", "exact decimal service ID on the peer")
	traffic.Flags().StringVar(&destination, "destination", "", "exact TLS destination as host:port")
	ingress := &cobra.Command{Use: "ingress", Short: "Inspect Link ingress (operator)"}
	ingress.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Print a Link ingress diagnostic report as JSON",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := connect(false)
			if err != nil {
				return err
			}
			out, err := s.api.LinkIngressStatus(cmd.Context())
			if err != nil {
				return err
			}
			return printJSON(out)
		},
	})
	link.AddCommand(traffic, ingress)
	return link
}
