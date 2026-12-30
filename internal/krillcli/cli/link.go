package cli

import (
	"errors"
	"regexp"
	"strconv"

	"github.com/spf13/cobra"
)

func newLinkCmd() *cobra.Command {
	link := &cobra.Command{Use: "link", Short: "Inspect and manage Krill Link"}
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
	for _, verb := range []string{"reserve", "release", "prepare", "start", "confirm", "return", "operation"} {
		ingress.AddCommand(ingressCommand(verb))
	}
	link.AddCommand(traffic, ingress, linkInventoryCommand())
	addLinkControls(link)
	return link
}

func ingressCommand(verb string) *cobra.Command {
	var request, head string
	var attempt int
	var peerID int64
	cmd := &cobra.Command{Use: verb + " ID", Args: usageArgs(cobra.ExactArgs(1))}
	switch verb {
	case "reserve", "release":
		cmd.Use = verb + " HOST PEER --expected-peer-id N"
		cmd.Args = usageArgs(cobra.ExactArgs(2))
		cmd.Flags().Int64Var(&peerID, "expected-peer-id", 0, "peer ID from ingress status")
	case "prepare":
		cmd.Use = "prepare --request-id ID --expected-head HEAD"
		cmd.Args = usageArgs(cobra.NoArgs)
		cmd.Flags().StringVar(&request, "request-id", "", "unique 32-character lowercase hex ID")
		cmd.Flags().StringVar(&head, "expected-head", "", "head reported by operation current")
	case "return":
		cmd.Flags().IntVar(&attempt, "attempt", 0, "explicit attempt number, starting at 1")
	case "operation":
		cmd.Use = "operation ID|current"
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		body := map[string]any{}
		switch verb {
		case "reserve", "release":
			if peerID <= 0 {
				return usageErr(errors.New("--expected-peer-id must be positive"))
			}
			body["host"], body["peer"], body["expected_peer_id"] = args[0], args[1], peerID
		case "prepare":
			if request == "" || head == "" {
				return usageErr(errors.New("--request-id and --expected-head are required"))
			}
			body["request_id"], body["expected_head"] = request, head
		default:
			if !(verb == "operation" && args[0] == "current") && !operationID.MatchString(args[0]) {
				return usageErr(errors.New("expected a 32-character lowercase hex operation ID"))
			}
			body["operation_id"] = args[0]
			if verb == "return" {
				if attempt <= 0 {
					return usageErr(errors.New("--attempt must be positive"))
				}
				body["attempt"] = attempt
			}
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		if verb == "operation" {
			out, err := s.api.IngressOperation(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return printJSON(out)
		}
		out, err := s.api.IngressCommand(cmd.Context(), verb, body)
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	return cmd
}

var operationID = regexp.MustCompile(`^[0-9a-f]{32}$`)
