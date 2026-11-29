package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/oplock"
)

type LinkPairingCodeInput struct {
	PeerName string `json:"peer_name" jsonschema:"name of the new client peer"`
}

func (s *Service) IssueLinkPairingCode(ctx context.Context, id Identity, in LinkPairingCodeInput) (link.IssuedPairingCode, error) {
	if err := s.requireLinkOperator(id); err != nil {
		return link.IssuedPairingCode{}, err
	}
	issued, err := s.link.IssuePairingCode(ctx, strings.TrimSpace(in.PeerName), "")
	switch {
	case errors.Is(err, link.ErrInvalidPeerName):
		return link.IssuedPairingCode{}, Invalid("invalid peer_name")
	case errors.Is(err, link.ErrWrongRole):
		return link.IssuedPairingCode{}, Conflict("Link is not a relay")
	case errors.Is(err, link.ErrPeerExists):
		return link.IssuedPairingCode{}, Conflict("a peer with that name exists")
	case err != nil:
		// Never log a database detail that might contain a pairing hash or key.
		return link.IssuedPairingCode{}, fmt.Errorf("link pairing code issuance failed (%T)", err)
	default:
		return issued, nil
	}
}

type LinkPairInput struct {
	Code string `json:"code" jsonschema:"one-time pairing code from the relay; never log it"`
}

func (s *Service) PairLink(ctx context.Context, id Identity, in LinkPairInput) error {
	if err := s.requireLinkOperator(id); err != nil {
		return err
	}
	ctx, stop := s.withStopping(ctx)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := oplock.Acquire(ctx, linkMutationLock); err != nil {
		return err
	}
	defer oplock.Release(linkMutationLock)
	err := s.link.PairIfUnpaired(ctx, in.Code)
	var failed *link.PairFailedError
	var refused *link.PairRefusedError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, link.ErrWrongRole):
		return Conflict("Link is not a client")
	case errors.Is(err, link.ErrAlreadyPaired):
		return &Error{Code: CodeAlreadyPaired, Message: "client is already paired; no code was redeemed"}
	case errors.Is(err, link.ErrBadCode):
		return Invalid("invalid pairing code")
	case errors.As(err, &failed):
		// category is selected locally from the network failure. The raw
		// error may name a dialed host or include a resolver's address.
		return Unavailable("pairing connection failed: " + failed.Category)
	case errors.As(err, &refused):
		// Client.Pair accepts only the protocol's known refusal categories.
		// A relay-supplied message is never logged or returned to the caller.
		switch refused.Category {
		case "rate_limited", "internal":
			return Unavailable("relay did not complete pairing: " + refused.Category)
		default:
			return Conflict("relay refused pairing: " + refused.Category)
		}
	default:
		return fmt.Errorf("link pairing failed (%T)", err)
	}
}

func (s *Service) SetLinkDestinations(ctx context.Context, id Identity, in EgressInput) error {
	if err := s.requireLinkOperator(id); err != nil {
		return err
	}
	ds, err := parseLinkDestinations(in, 0)
	if err != nil {
		return err
	}
	switch err := s.link.SetDestinations(ctx, ds); {
	case errors.Is(err, link.ErrWrongRole):
		return Conflict("Link is not a relay")
	case errors.Is(err, link.ErrBadDestination), errors.Is(err, link.ErrTooManyDestinations):
		return Invalid("invalid relay destination list")
	default:
		return err
	}
}

type LinkOrgGrantsInput struct {
	Orgs []int64 `json:"orgs" jsonschema:"complete list of granted organization IDs; pass [] to clear it"`
}

func (s *Service) SetLinkOrgGrants(ctx context.Context, id Identity, in LinkOrgGrantsInput) error {
	if err := s.requireLinkOperator(id); err != nil {
		return err
	}
	if in.Orgs == nil {
		return Invalid("orgs must be an array of organization IDs")
	}
	var rollback *link.RollbackRefusal
	switch err := s.link.SetOrgGrants(ctx, in.Orgs, s.egressGate); {
	case errors.Is(err, link.ErrWrongRole):
		return Conflict("Link is not a client")
	case errors.Is(err, link.ErrInvalidOrgGrant):
		return Invalid("orgs contains an invalid organization ID")
	case errors.As(err, &rollback):
		return Conflict("the rollback binary is not compatible with Link egress")
	default:
		return err
	}
}
