package link

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	db "github.com/proshik/krill/internal/database/gen"
)

// Destinations is the relay's destination list.
func (s *Store) Destinations(ctx context.Context) ([]Destination, error) {
	return readLinkDestinations(ctx, s.q)
}

func readLinkDestinations(ctx context.Context, q *db.Queries) ([]Destination, error) {
	rows, err := q.ListLinkDestinations(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Destination, 0, len(rows))
	for _, r := range rows {
		out = append(out, Destination{Host: r.Host, Port: int(r.Port)})
	}
	return out, nil
}

// confirmedDestinations waits out any earlier edit whose COMMIT may still
// be in flight. Read the list in a separate statement after taking the lock
// so READ COMMITTED sees whichever set actually committed.
func (s *Store) confirmedDestinations(ctx context.Context) (ds []Destination, err error) {
	err = s.inTx(ctx, func(q *db.Queries) error {
		if _, err := q.LockLinkSettings(ctx); err != nil {
			return err
		}
		ds, err = readLinkDestinations(ctx, q)
		return err
	})
	return ds, err
}

// MaxDestinations bounds the relay's list: the whole list travels in one
// control line (maxMessage) to every client, in its hello and in lists. Fifty
// names of the longest DNS length still fit.
const MaxDestinations = 50

// ErrTooManyDestinations refuses a destination past MaxDestinations.
var ErrTooManyDestinations = errors.New("the relay's destination list is full")

// errDestinationCommitUnknown asks the relay to recheck the persisted list.
// It never changes the mutation's failure response into a success.
var errDestinationCommitUnknown = errors.New("destination list commit outcome unknown")

func commitResultUnknown(err error) bool {
	if pgconn.SafeToRetry(err) || errors.Is(err, pgx.ErrTxCommitRollback) || errors.Is(err, pgx.ErrTxClosed) {
		return false // not sent or known not to have committed
	}
	var serverErr *pgconn.PgError
	if errors.As(err, &serverErr) {
		return strings.HasPrefix(serverErr.Code, "08") || serverErr.Code == "40003" ||
			serverErr.SeverityUnlocalized == "FATAL" || serverErr.SeverityUnlocalized == "PANIC"
	}
	return true // no definitive server reply
}

// editLinkLists serializes every instance-wide list write, including the
// incremental UI edits. Check the persisted role under the settings row
// lock: a failed runtime apply may leave the two roles out of sync.
func (s *Store) editLinkLists(ctx context.Context, role string, edit func(*db.Queries) (bool, error)) (bool, error) {
	var changed bool
	commitAttempted, err := s.inTxResult(ctx, func(q *db.Queries) error {
		row, err := q.LockLinkSettings(ctx)
		if err != nil {
			return err
		}
		if row.Role != role {
			return ErrWrongRole
		}
		changed, err = edit(q)
		return err
	})
	if err != nil && commitAttempted && changed && role == RoleRelay && commitResultUnknown(err) {
		return false, fmt.Errorf("%w: %w", errDestinationCommitUnknown, err)
	}
	return changed && err == nil, err
}

// addDestination adds d to the relay's list; false when it was there.
func (s *Store) addDestination(ctx context.Context, d Destination) (bool, error) {
	return s.editLinkLists(ctx, RoleRelay, func(q *db.Queries) (bool, error) {
		n, err := q.CountLinkDestinations(ctx)
		if err != nil {
			return false, err
		}
		if n >= MaxDestinations {
			ok, err := q.LinkDestinationAllowed(ctx, db.LinkDestinationAllowedParams{Host: d.Host, Port: int32(d.Port)})
			if err != nil || ok {
				return false, err
			}
			return false, ErrTooManyDestinations
		}
		rows, err := q.AddLinkDestination(ctx, db.AddLinkDestinationParams{Host: d.Host, Port: int32(d.Port)})
		return rows == 1, err
	})
}

// removeDestination removes d from the relay's list; false when absent.
func (s *Store) removeDestination(ctx context.Context, d Destination) (bool, error) {
	return s.editLinkLists(ctx, RoleRelay, func(q *db.Queries) (bool, error) {
		n, err := q.DeleteLinkDestination(ctx, db.DeleteLinkDestinationParams{Host: d.Host, Port: int32(d.Port)})
		return n == 1, err
	})
}

// replaceDestinations writes only the differences. want is normalized and
// unique and has already passed the relay's bound.
func (s *Store) replaceDestinations(ctx context.Context, want []Destination) (bool, error) {
	return s.editLinkLists(ctx, RoleRelay, func(q *db.Queries) (bool, error) {
		have, err := readLinkDestinations(ctx, q)
		if err != nil {
			return false, err
		}
		remove, add := linkSetDifference(have, want)
		for _, d := range remove {
			if _, err := q.DeleteLinkDestination(ctx, db.DeleteLinkDestinationParams{Host: d.Host, Port: int32(d.Port)}); err != nil {
				return false, err
			}
		}
		for _, d := range add {
			if _, err := q.AddLinkDestination(ctx, db.AddLinkDestinationParams{Host: d.Host, Port: int32(d.Port)}); err != nil {
				return false, err
			}
		}
		return len(remove)+len(add) > 0, nil
	})
}

// destinationAllowed reports whether d is on the relay's list.
func (s *Store) destinationAllowed(ctx context.Context, d Destination) (bool, error) {
	return s.q.LinkDestinationAllowed(ctx, db.LinkDestinationAllowedParams{Host: d.Host, Port: int32(d.Port)})
}

// Grants lists the organizations granted the link.
func (s *Store) Grants(ctx context.Context) (map[int64]bool, error) {
	ids, err := s.q.ListLinkOrgGrants(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// Granted reports whether an organization is granted the link.
func (s *Store) Granted(ctx context.Context, orgID int64) (bool, error) {
	return s.q.LinkOrgGranted(ctx, orgID)
}

// setGrant grants or revokes an organization; false if nothing changed.
func (s *Store) setGrant(ctx context.Context, orgID int64, on bool) (bool, error) {
	return s.editLinkLists(ctx, RoleClient, func(q *db.Queries) (bool, error) {
		if on {
			n, err := q.GrantLinkOrg(ctx, orgID)
			return n == 1, err
		}
		if s.checkGrantRevocation != nil {
			if err := s.checkGrantRevocation(); err != nil {
				return false, err
			}
		}
		n, err := q.RevokeLinkOrg(ctx, orgID)
		return n == 1, err
	})
}

func (s *Store) replaceGrants(ctx context.Context, want []int64, allowAdd func(context.Context) error) (bool, error) {
	return s.editLinkLists(ctx, RoleClient, func(q *db.Queries) (bool, error) {
		have, err := q.ListLinkOrgGrants(ctx)
		if err != nil || slices.Equal(have, want) {
			return false, err
		}
		if len(want) != 0 {
			valid, err := q.LockLinkGrantOrganizations(ctx, want)
			if err != nil {
				return false, err
			}
			if !slices.Equal(valid, want) {
				return false, ErrInvalidOrgGrant
			}
		}
		remove, add := linkSetDifference(have, want)
		if len(add) != 0 {
			if err := allowAdd(ctx); err != nil {
				return false, err
			}
		}
		if len(remove) != 0 && s.checkGrantRevocation != nil {
			if err := s.checkGrantRevocation(); err != nil {
				return false, err
			}
		}
		for _, id := range remove {
			if _, err := q.RevokeLinkOrg(ctx, id); err != nil {
				return false, err
			}
		}
		for _, id := range add {
			if _, err := q.GrantLinkOrg(ctx, id); err != nil {
				return false, err
			}
		}
		return true, nil
	})
}

// linkSetDifference compares two validated, deduplicated lists, ignoring order.
func linkSetDifference[T comparable](have, want []T) (remove, add []T) {
	old := make(map[T]bool, len(have))
	for _, v := range have {
		old[v] = true
	}
	keep := make(map[T]bool, len(want))
	for _, v := range want {
		keep[v] = true
	}
	for _, v := range have {
		if !keep[v] {
			remove = append(remove, v)
		}
	}
	for _, v := range want {
		if !old[v] {
			add = append(add, v)
		}
	}
	return remove, add
}

// AppDestinations is an app's saved selection.
func (s *Store) AppDestinations(ctx context.Context, appID int64) ([]Destination, error) {
	rows, err := s.q.ListAppLinkDestinations(ctx, appID)
	if err != nil {
		return nil, err
	}
	out := make([]Destination, 0, len(rows))
	for _, r := range rows {
		out = append(out, Destination{Host: r.Host, Port: int(r.Port)})
	}
	return out, nil
}

// setAppDestinations replaces one app's saved selection only while the
// client's persisted role and grant allow it. Settings precedes the app row
// lock; grant edits take settings too, and never wait for AppRouting.
func (s *Store) setAppDestinations(ctx context.Context, orgID, appID int64, ds []Destination, check func(saved []Destination) error) (bool, error) {
	var changed bool
	err := s.inTx(ctx, func(q *db.Queries) error {
		settings, err := q.LockLinkSettings(ctx)
		if err != nil {
			return err
		}
		if settings.Role != RoleClient {
			return ErrNotGranted
		}
		granted, err := q.LinkOrgGranted(ctx, orgID)
		if err != nil {
			return err
		}
		if !granted {
			return ErrNotGranted
		}
		if _, err := q.LockLinkEgressApp(ctx, appID); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotGranted
		} else if err != nil {
			return err
		}
		app, err := q.GetLinkEgressAppPath(ctx, appID)
		if err != nil {
			return err
		}
		if app.OrgID != orgID {
			return ErrNotGranted
		}
		rows, err := q.ListAppLinkDestinations(ctx, appID)
		if err != nil {
			return err
		}
		saved := make([]Destination, 0, len(rows))
		for _, r := range rows {
			saved = append(saved, Destination{Host: r.Host, Port: int(r.Port)})
		}
		if slices.Equal(saved, ds) {
			return nil
		}
		if check != nil {
			if err := check(saved); err != nil {
				return err
			}
		}
		if err := q.DeleteAppLinkDestinations(ctx, appID); err != nil {
			return err
		}
		for _, d := range ds {
			if err := q.AddAppLinkDestination(ctx, db.AddAppLinkDestinationParams{ApplicationID: appID, Host: d.Host, Port: int32(d.Port)}); err != nil {
				return err
			}
			if !slices.Contains(saved, d) {
				if err := q.RefreshLinkEgressServed(ctx, db.RefreshLinkEgressServedParams{ApplicationID: appID, Host: d.Host, Port: int32(d.Port)}); err != nil {
					return err
				}
			}
		}
		changed = true
		return nil
	})
	return changed && err == nil, err
}

// egressDecision reads whether the app's organization is granted and whether
// d is in its saved selection.
func (s *Store) egressDecision(ctx context.Context, appID int64, d Destination) (granted, selected bool, err error) {
	r, err := s.q.LinkEgressDecision(ctx, db.LinkEgressDecisionParams{AppID: appID, Host: d.Host, Port: int32(d.Port)})
	return r.Granted, r.Selected, err
}

// EgressApp is one app with a saved selection.
type EgressApp struct {
	ID      int64
	OrgID   int64
	Path    string // project/environment/app
	Granted bool
	Saved   []Destination
}

// egressApps lists every app with a saved selection, by id.
func (s *Store) egressApps(ctx context.Context) (map[int64]*EgressApp, error) {
	rows, err := s.q.ListLinkEgressApps(ctx)
	if err != nil {
		return nil, err
	}
	out := map[int64]*EgressApp{}
	for _, r := range rows {
		a := out[r.ApplicationID]
		if a == nil {
			a = &EgressApp{ID: r.ApplicationID, OrgID: r.OrgID, Granted: r.Granted,
				Path: r.ProjectName + "/" + r.EnvName + "/" + r.AppName}
			out[r.ApplicationID] = a
		}
		a.Saved = append(a.Saved, Destination{Host: r.Host, Port: int(r.Port)})
	}
	return out, nil
}

// existingApps reports which IDs still have an application row. A Swarm
// snapshot may retain a service or task after that row was deleted.
func (s *Store) existingApps(ctx context.Context, appIDs []int64) (map[int64]bool, error) {
	out := map[int64]bool{}
	if len(appIDs) == 0 {
		return out, nil
	}
	ids, err := s.q.ListExistingLinkEgressApps(ctx, appIDs)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// appliedEgress is the part of deployments.applied_config the link reads:
// the selection the deployment was built with (deploy.AppliedConfig.Egress,
// same JSON key).
type appliedEgress struct {
	Egress []string `json:"egress"`
}

// appliedSelections returns, for each listed app, its newest successful
// deployment that recorded a link selection and that selection — a
// deployment by a release without egress (a rollback) records none and does
// not count as "nothing". An app without such a deployment has no entry.
func (s *Store) appliedSelections(ctx context.Context, appIDs []int64) (map[int64]appliedRec, error) {
	out := map[int64]appliedRec{}
	if len(appIDs) == 0 {
		return out, nil
	}
	rows, err := s.q.ListLatestLinkApplied(ctx, appIDs)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		var a appliedEgress
		if json.Unmarshal(r.AppliedConfig, &a) != nil {
			continue
		}
		rec := appliedRec{id: r.ID}
		for _, e := range a.Egress {
			if d, err := ParseDestinationString(e); err == nil {
				rec.dests = append(rec.dests, d)
			}
		}
		out[r.ApplicationID] = rec
	}
	return out, nil
}

// served lists the names the sidecar answers for, by app.
func (s *Store) served(ctx context.Context) (map[int64][]servedRec, error) {
	rows, err := s.q.ListLinkEgressServed(ctx)
	if err != nil {
		return nil, err
	}
	out := map[int64][]servedRec{}
	for _, r := range rows {
		out[r.ApplicationID] = append(out[r.ApplicationID], servedRec{dest: Destination{Host: r.Host, Port: int(r.Port)}, floor: r.DeployFloor})
	}
	return out, nil
}

// recordServed seeds the floor of each name. Only Prepare refreshes existing
// floors here; periodically observing an old applied selection must not move
// the floor past the very deployment that is retiring it.
func (s *Store) recordServed(ctx context.Context, appID int64, ds []Destination, prepare bool) error {
	for _, d := range ds {
		if err := s.q.AddLinkEgressServed(ctx, db.AddLinkEgressServedParams{ApplicationID: appID, Host: d.Host, Port: int32(d.Port), RefreshFloor: prepare}); err != nil {
			return err
		}
	}
	return nil
}

// retireServed forgets names the sidecar no longer answers for.
func (s *Store) retireServed(ctx context.Context, appID int64, ds []servedRec) error {
	for _, r := range ds {
		if err := s.q.DeleteLinkEgressServed(ctx, db.DeleteLinkEgressServedParams{ApplicationID: appID, Host: r.dest.Host, Port: int32(r.dest.Port), DeployFloor: r.floor}); err != nil {
			return err
		}
	}
	return nil
}

// appPath is an app's project/environment/app and organization; false when
// the app is gone.
func (s *Store) appPath(ctx context.Context, appID int64) (string, int64, bool, error) {
	r, err := s.q.GetLinkEgressAppPath(ctx, appID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	return r.ProjectName + "/" + r.EnvName + "/" + r.AppName, r.OrgID, true, nil
}
