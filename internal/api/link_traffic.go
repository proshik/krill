package api

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/link"
)

type LinkTrafficInput struct {
	Peer        string  `json:"peer" jsonschema:"Paired client name on the relay"`
	ServiceID   *int64  `json:"service_id,omitempty" jsonschema:"Exact service ID on that peer, not on the relay"`
	Destination *string `json:"destination,omitempty" jsonschema:"Exact TLS destination as host:port"`
}

type LinkTrafficSnapshot struct {
	Peer   string `json:"peer"`
	PeerID int64  `json:"peer_id"`
	link.TrafficSnapshot
}

func (s *Service) LinkTraffic(ctx context.Context, id Identity, in LinkTrafficInput) (LinkTrafficSnapshot, error) {
	if err := s.requireLinkOperator(id); err != nil {
		return LinkTrafficSnapshot{}, err
	}
	if !link.ValidPeerName(in.Peer) {
		return LinkTrafficSnapshot{}, Invalid("a valid peer name is required")
	}
	var destination string
	if in.Destination != nil {
		parsed, err := link.ParseDestinationString(*in.Destination)
		if err != nil {
			return LinkTrafficSnapshot{}, Invalid("expected destination as host:port")
		}
		destination = parsed.String()
	}
	if s.link.Role() != link.RoleRelay {
		return LinkTrafficSnapshot{}, Conflict("Link traffic requires the relay role")
	}
	peerID, sample, err := s.link.RelayTraffic(ctx, in.Peer, in.ServiceID, destination)
	if errors.Is(err, pgx.ErrNoRows) {
		return LinkTrafficSnapshot{}, NotFound("Link peer not found")
	}
	if err != nil {
		return LinkTrafficSnapshot{}, err
	}
	return LinkTrafficSnapshot{Peer: in.Peer, PeerID: peerID, TrafficSnapshot: sample}, nil
}
