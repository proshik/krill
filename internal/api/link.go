package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/hostshare"
	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/oplock"
	"github.com/proshik/krill/internal/panel"
)

// SetLink wires the same Link service and rollback check used by the UI.
func (s *Service) SetLink(l *link.Service, gate func(context.Context) error) {
	s.link, s.egressGate = l, gate
}

func (s *Service) requireLinkOperator(id Identity) error {
	if !id.CanOperateLink() {
		return Forbidden("Link requires an operator token whose owner is an organization admin and instance admin")
	}
	if s.link == nil {
		return NotFound("Link is unavailable")
	}
	return nil
}

// LinkStatus is an allowlist of operator-visible fields. Do not serialize the
// storage rows or live diagnostics: they contain keys, PEMs and raw errors.
type LinkStatus struct {
	Role         string              `json:"role"`
	LinkHost     string              `json:"link_host,omitempty"`
	Certificates map[string]LinkCert `json:"certificates,omitempty"`
	Peers        []LinkPeerStatus    `json:"peers,omitempty"`
	OpenCodes    []LinkOpenCode      `json:"open_codes,omitempty"`
	Destinations []string            `json:"destinations,omitempty"`
	OrgGrants    []int64             `json:"org_grants,omitempty"`
	Client       *LinkClientStatus   `json:"client,omitempty"`
	Errors       []string            `json:"errors,omitempty"`
}

type LinkCert struct {
	SHA256   string    `json:"sha256"`
	NotAfter time.Time `json:"not_after"`
}

type LinkPeerStatus struct {
	Name            string   `json:"name"`
	Certificate     LinkCert `json:"certificate"`
	Connected       bool     `json:"connected"`
	RefusalCategory string   `json:"refusal_category,omitempty"`
}

type LinkOpenCode struct {
	PeerName  string    `json:"peer_name"`
	ExpiresAt time.Time `json:"expires_at"`
}

type LinkClientStatus struct {
	State         string `json:"state"`
	RelaySNI      string `json:"relay_sni,omitempty"`
	RelayCASHA256 string `json:"relay_ca_sha256,omitempty"`
	ErrorCategory string `json:"error_category,omitempty"`
}

func (s *Service) LinkStatus(ctx context.Context, id Identity) (LinkStatus, error) {
	if err := s.requireLinkOperator(id); err != nil {
		return LinkStatus{}, err
	}
	row, err := s.link.Settings(ctx)
	if err != nil {
		return LinkStatus{}, err
	}
	out := LinkStatus{Role: row.Role, Certificates: make(map[string]LinkCert)}
	cert := func(name string, pem *string) {
		if pem == nil {
			return
		}
		c, err := link.ParseCert(*pem)
		if err != nil {
			out.Errors = append(out.Errors, "invalid_"+name+"_certificate")
			return
		}
		fp, err := link.CertFingerprint(*pem)
		if err != nil {
			out.Errors = append(out.Errors, "invalid_"+name+"_certificate")
			return
		}
		out.Certificates[name] = LinkCert{SHA256: fp, NotAfter: c.NotAfter}
	}
	if row.Role != link.RoleOff {
		cert("gateway", row.GatewayCert)
		cert("listener", row.ListenerCert)
		if s.link.ListenError() != nil {
			out.Errors = append(out.Errors, "listener_unavailable")
		}
	}
	switch row.Role {
	case link.RoleRelay:
		if row.LinkHost != nil {
			out.LinkHost = *row.LinkHost
		}
		cert("ca", row.CaCert)
		cert("server", row.ServerCert)
		holders, err := s.link.LinkHostConflicts(ctx)
		if err != nil {
			return LinkStatus{}, err
		}
		if len(holders) != 0 {
			out.Errors = append(out.Errors, "link_host_conflict")
		}
		if s.link.RelayError() != nil {
			out.Errors = append(out.Errors, "relay_certificates_unavailable")
		}
		peers, err := s.link.Peers(ctx)
		if err != nil {
			return LinkStatus{}, err
		}
		for _, p := range peers {
			v := LinkPeerStatus{Name: p.Peer.Name, Connected: p.Connected, Certificate: LinkCert{SHA256: p.Peer.CertSha256, NotAfter: p.Peer.CertNotAfter}}
			if p.Refusal != nil {
				v.RefusalCategory = p.Refusal.Category
			}
			out.Peers = append(out.Peers, v)
		}
		codes, err := s.link.OpenCodes(ctx)
		if err != nil {
			return LinkStatus{}, err
		}
		for _, c := range codes {
			out.OpenCodes = append(out.OpenCodes, LinkOpenCode{PeerName: c.PeerName, ExpiresAt: c.ExpiresAt})
		}
		ds, err := s.link.Destinations(ctx)
		if err != nil {
			return LinkStatus{}, err
		}
		out.Destinations = destinationStrings(ds)
	case link.RoleClient:
		cert("client", row.ClientCert)
		st := s.link.ClientStatus()
		out.Client = &LinkClientStatus{State: st.State, ErrorCategory: st.Category}
		if row.RelaySni != nil {
			out.Client.RelaySNI = *row.RelaySni
		}
		if row.RelayCaSha256 != nil {
			out.Client.RelayCASHA256 = *row.RelayCaSha256
		}
		grants, err := s.link.Grants(ctx)
		if err != nil {
			return LinkStatus{}, err
		}
		for orgID, enabled := range grants {
			if enabled {
				out.OrgGrants = append(out.OrgGrants, orgID)
			}
		}
		slices.Sort(out.OrgGrants)
		ds, _ := s.link.ClientRelayDestinations()
		out.Destinations = destinationStrings(ds)
	}
	return out, nil
}

// linkMutationLock orders API read/compare/write sequences. The Link service
// itself owns the actual lifecycle and host-reservation locks.
const linkMutationLock = "api:link-mutation"

type LinkRoleInput struct {
	Role     string `json:"role" jsonschema:"off, client, or relay"`
	LinkHost string `json:"link_host,omitempty" jsonschema:"public Link hostname; required for relay"`
}

func (s *Service) SetLinkRole(ctx context.Context, id Identity, in LinkRoleInput) error {
	if err := s.requireLinkOperator(id); err != nil {
		return err
	}
	var host string
	switch in.Role {
	case link.RoleRelay:
		var err error
		host, err = panel.NormalizeHost(in.LinkHost)
		if err != nil {
			return Invalid("invalid link_host")
		}
	case link.RoleOff, link.RoleClient:
		if in.LinkHost != "" {
			return Invalid("link_host is only valid for relay")
		}
	default:
		return Invalid("role must be off, client, or relay")
	}
	// Serialize the read/compare/mutate sequence between API calls. The
	// underlying service still owns its role and host reservation checks.
	if err := oplock.Acquire(ctx, linkMutationLock); err != nil {
		return err
	}
	defer oplock.Release(linkMutationLock)
	// SetRelay checks prerequisites and reserves the hostname even when
	// the requested configuration is already in use.
	if in.Role != link.RoleRelay {
		row, err := s.link.Settings(ctx)
		if err != nil {
			return err
		}
		if row.Role == in.Role && s.link.Role() == in.Role &&
			(in.Role == link.RoleOff || s.link.ListenError() == nil) {
			return nil
		}
	}
	switch in.Role {
	case link.RoleOff:
		return s.link.SetOff(ctx)
	case link.RoleClient:
		if s.link.ListenRequirement() != nil {
			return Conflict("link listener requirements are not met")
		}
		return s.link.SetClient(ctx)
	default:
		if s.link.RelayRequirement() != nil {
			return Conflict("link relay requirements are not met")
		}
		err := s.link.SetRelay(ctx, host)
		var conflict *hostshare.ConflictError
		if errors.As(err, &conflict) {
			return Conflict("link_host is already reserved")
		}
		if err == nil && (s.link.RelayError() != nil || s.link.ListenError() != nil) {
			return Conflict("link relay is not ready")
		}
		return err
	}
}

// AppLinkStatus separates saved and offered destinations from their deploy
// state. Pending compares the saved selection to the last successful deploy
// that knows about egress, with no prior application treated as an empty set.
type AppLinkStatus struct {
	Connected bool     `json:"connected"`
	Saved     []string `json:"saved"`
	Offered   []string `json:"offered"`
	Pending   bool     `json:"pending"`
}

type EgressInput struct {
	Destinations []string `json:"destinations" jsonschema:"complete list of TLS host:port destinations; pass [] to clear it"`
}

type EgressResult struct {
	Pending bool `json:"pending"`
}

func (s *Service) linkAppID(ctx context.Context, id Identity, ref string) (int64, error) {
	if s.link == nil {
		return 0, NotFound("app Link is unavailable")
	}
	granted, err := s.link.Granted(ctx, id.OrgID)
	if err != nil {
		return 0, err
	}
	if !granted {
		return 0, NotFound("app Link is unavailable")
	}
	a, err := s.resolveApp(ctx, id, ref)
	return a.ID, err
}

func (s *Service) AppLink(ctx context.Context, id Identity, ref string) (AppLinkStatus, error) {
	appID, err := s.linkAppID(ctx, id, ref)
	if err != nil {
		return AppLinkStatus{}, err
	}
	saved, err := s.link.AppDestinations(ctx, appID)
	if err != nil {
		return AppLinkStatus{}, err
	}
	offered, _ := s.link.ClientRelayDestinations()
	out := AppLinkStatus{
		Connected: s.link.ClientStatus().State == link.StateConnected,
		Saved:     destinationStrings(saved),
		Offered:   destinationStrings(offered),
	}
	out.Pending, err = s.egressPending(ctx, appID, out.Saved)
	return out, err
}

func (s *Service) SetAppEgress(ctx context.Context, id Identity, ref string, in EgressInput) (EgressResult, error) {
	appID, err := s.linkAppID(ctx, id, ref)
	if err != nil {
		return EgressResult{}, err
	}
	if err := requireWrite(id); err != nil {
		return EgressResult{}, err
	}
	ds, err := parseLinkDestinations(in, link.MaxDestinations)
	if err != nil {
		return EgressResult{}, err
	}
	if s.egressGate == nil || s.egressGate(ctx) != nil {
		return EgressResult{}, Conflict("the rollback binary is not compatible with Link egress")
	}
	want := destinationStrings(ds)
	switch err := s.link.SetAppDestinations(ctx, id.OrgID, appID, ds); {
	case errors.Is(err, link.ErrNotGranted):
		return EgressResult{}, NotFound("app Link is unavailable")
	case errors.Is(err, link.ErrNotOffered):
		return EgressResult{}, Invalid("a selected destination is not offered by the relay")
	case err != nil:
		return EgressResult{}, err
	}
	pending, err := s.egressPending(ctx, appID, want)
	return EgressResult{Pending: pending}, err
}

// A positive rawLimit preserves the app selection input bound. The relay's
// bound is on the deduplicated set checked by Link itself.
func parseLinkDestinations(in EgressInput, rawLimit int) ([]link.Destination, error) {
	if in.Destinations == nil {
		return nil, Invalid("destinations must be an array of host:port entries")
	}
	if rawLimit > 0 && len(in.Destinations) > rawLimit {
		return nil, Invalid(fmt.Sprintf("destinations must be an array of at most %d host:port entries", rawLimit))
	}
	ds := make([]link.Destination, 0, len(in.Destinations))
	for _, raw := range in.Destinations {
		d, err := link.ParseDestinationString(raw)
		if err != nil {
			return nil, Invalid("invalid destination; expected a TLS host:port")
		}
		ds = append(ds, d)
	}
	return link.SortDestinations(ds), nil
}

func destinationStrings(ds []link.Destination) []string {
	out := make([]string, 0, len(ds))
	for _, d := range ds {
		out = append(out, d.String())
	}
	slices.Sort(out)
	return out
}

func (s *Service) egressPending(ctx context.Context, appID int64, saved []string) (bool, error) {
	rows, err := s.q.ListLatestLinkApplied(ctx, []int64{appID})
	if err != nil {
		return false, err
	}
	var previous deploy.AppliedConfig
	if len(rows) > 0 {
		if err := json.Unmarshal(rows[0].AppliedConfig, &previous); err != nil {
			return false, fmt.Errorf("invalid applied egress configuration for app %d", appID)
		}
	}
	slices.Sort(previous.Egress)
	return !slices.Equal(previous.Egress, saved), nil
}

type LinkPeerInput struct {
	Name string `json:"name" jsonschema:"relay peer name"`
}

// RemoveLinkPeer makes absence the desired state. If a concurrent removal
// has already deleted the peer, there is nothing left to do.
func (s *Service) RemoveLinkPeer(ctx context.Context, id Identity, in LinkPeerInput) error {
	if err := s.requireLinkOperator(id); err != nil {
		return err
	}
	if !link.ValidPeerName(in.Name) {
		return Invalid("invalid peer name")
	}
	if err := oplock.Acquire(ctx, linkMutationLock); err != nil {
		return err
	}
	defer oplock.Release(linkMutationLock)
	if s.link.Role() != link.RoleRelay {
		return Conflict("Link is not a relay")
	}
	peers, err := s.q.ListLinkPeers(ctx)
	if err != nil {
		return err
	}
	for _, p := range peers {
		if p.Name == in.Name {
			err := s.link.RemovePeer(ctx, p.ID)
			if !errors.Is(err, link.ErrPeerGone) {
				return err
			}
			break
		}
	}
	return nil
}

// UnpairLink forgets only the client's saved credentials. The relay's peer
// is independently managed by the relay operator.
func (s *Service) UnpairLink(ctx context.Context, id Identity) error {
	if err := s.requireLinkOperator(id); err != nil {
		return err
	}
	if err := oplock.Acquire(ctx, linkMutationLock); err != nil {
		return err
	}
	defer oplock.Release(linkMutationLock)
	if s.link.Role() != link.RoleClient {
		return Conflict("Link is not a client")
	}
	row, err := s.link.Settings(ctx)
	if err != nil {
		return err
	}
	if row.RelayAddr == nil && row.RelaySni == nil && row.RelayCaSha256 == nil &&
		row.ClientCert == nil && row.ClientKey == nil && !row.PairedAt.Valid {
		return nil
	}
	return s.link.ForgetRelay(ctx)
}
