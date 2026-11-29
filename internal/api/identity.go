package api

import (
	"context"
	"errors"
	"time"

	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
)

// Level is the capability stamped on a token at issuance.
type Level string

const (
	LevelRead  Level = "read"
	LevelWrite Level = "write"
	// LevelProvision can do everything LevelWrite can, and also create
	// logical databases, image apps, domains and database links. It is a level
	// of its own so tokens issued for CI deploys never gain creation rights.
	LevelProvision Level = "provision"
	// LevelOperator adds instance-wide Link operations to provisioning.
	LevelOperator Level = "operator"
)

// Valid reports whether l is a level a token can be issued at.
func (l Level) Valid() bool {
	return l == LevelRead || l == LevelWrite || l == LevelProvision || l == LevelOperator
}

var (
	ErrInvalidToken = errors.New("invalid api token")
	ErrTokenExpired = errors.New("api token expired")
	ErrNoMembership = errors.New("token owner is no longer a member of the organization")
)

// Identity is the resolved caller behind an API token.
type Identity struct {
	UserID        int64
	OrgID         int64
	TokenID       int64
	Level         Level
	Role          auth.Role
	InstanceAdmin bool
}

// orgAdmin reports whether the resolved role is one of the two admin roles.
func (i Identity) orgAdmin() bool {
	return i.Role == auth.RoleAdmin || i.Role == auth.RoleOwner
}

// CanWrite requires both an explicit write-capable level and a live org
// admin role. Unknown levels, including levels added by a newer release,
// never grant mutations to a binary that does not recognize them.
func (i Identity) CanWrite() bool {
	return ((i.Level == LevelWrite || i.Level == LevelProvision) && i.orgAdmin()) || i.CanOperateLink()
}

// CanProvision reports whether this caller may create org-scoped resources.
func (i Identity) CanProvision() bool {
	return (i.Level == LevelProvision && i.orgAdmin()) || i.CanOperateLink()
}

// CanOperateLink requires operator level and both live admin privileges.
func (i Identity) CanOperateLink() bool {
	return i.Level == LevelOperator && i.InstanceAdmin && i.orgAdmin()
}

// TokenStore is the subset of the generated queries the authenticator needs.
type TokenStore interface {
	ListAPITokensByPrefix(ctx context.Context, prefix string) ([]db.ApiToken, error)
	TouchAPIToken(ctx context.Context, id int64) error
	GetUserIsAdmin(ctx context.Context, id int64) (bool, error)
}

// MemberResolver reports a user's live role in an organization.
type MemberResolver interface {
	Membership(ctx context.Context, userID, orgID int64) (auth.Role, bool, error)
}

// Authenticator turns a bearer token into an Identity.
type Authenticator struct {
	tokens  TokenStore
	members MemberResolver
}

func NewAuthenticator(t TokenStore, m MemberResolver) *Authenticator {
	return &Authenticator{tokens: t, members: m}
}

// Authenticate verifies the token and resolves the caller's live rights.
//
// A CREDENTIAL failure returns one of the sentinel errors (ErrInvalidToken,
// ErrTokenExpired, ErrNoMembership) and no Identity; callers must answer all
// three identically — telling "unknown token" from "expired" is free
// reconnaissance. An INFRASTRUCTURE failure — the token lookup itself failing,
// e.g. Postgres unreachable — returns that error unwrapped, and it matches
// none of the sentinels. Callers MUST branch on the sentinels rather than
// treating every error as a rejected credential: answering 401 when the
// database is down tells an agent its token is bad and sends the operator off
// reissuing perfectly good tokens.
func (a *Authenticator) Authenticate(ctx context.Context, plain string, now time.Time) (Identity, error) {
	if plain == "" {
		return Identity{}, ErrInvalidToken
	}
	rows, err := a.tokens.ListAPITokensByPrefix(ctx, PrefixOf(plain))
	if err != nil {
		return Identity{}, err
	}
	for _, row := range rows {
		if !TokenMatches(row.TokenHash, plain) {
			continue
		}
		if row.ExpiresAt.Valid && !row.ExpiresAt.Time.After(now) {
			return Identity{}, ErrTokenExpired
		}
		role, ok, err := a.members.Membership(ctx, row.UserID, row.OrgID)
		if err != nil {
			// Infrastructure failure, not a credential problem: return it
			// unwrapped so RequireAPIToken answers 503 rather than 401.
			return Identity{}, err
		}
		if !ok {
			return Identity{}, ErrNoMembership
		}
		// Only operator tokens use the global flag; lower levels never gain
		// rights from it. Resolve it for every request, not per MCP session.
		level := Level(row.Level)
		var instanceAdmin bool
		if level == LevelOperator {
			instanceAdmin, err = a.tokens.GetUserIsAdmin(ctx, row.UserID)
			if err != nil {
				return Identity{}, err
			}
		}
		// Best-effort: a failed touch must not fail the request.
		_ = a.tokens.TouchAPIToken(ctx, row.ID)
		return Identity{
			UserID:        row.UserID,
			OrgID:         row.OrgID,
			TokenID:       row.ID,
			Level:         level,
			InstanceAdmin: instanceAdmin,
			Role:          role,
		}, nil
	}
	return Identity{}, ErrInvalidToken
}

// identityCtxKey is the context key both agent-facing adapters use to carry
// the caller's resolved Identity from RequireAPIToken (internal/server)
// through to their own handlers. It lives here, in internal/api, rather than
// in internal/server where RequireAPIToken is defined: the MCP adapter
// (internal/mcpsrv) needs to read it too, and internal/mcpsrv must not import
// internal/server (internal/server mounts internal/mcpsrv's handler, so that
// import would cycle). Both adapters importing internal/api already is what
// makes this the one place both can reach.
type identityCtxKey struct{}

// WithIdentity returns a copy of ctx carrying id, retrievable via IdentityFrom.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityCtxKey{}, id)
}

// IdentityFrom reads the Identity stashed by WithIdentity. ok is false when
// none is present — a route reachable without going through RequireAPIToken
// first, or (for the MCP adapter) a tool handler invoked on a request that
// somehow bypassed it. Callers should treat that as an internal error, not
// silently zero-value the caller's identity.
func IdentityFrom(ctx context.Context) (Identity, bool) {
	v, ok := ctx.Value(identityCtxKey{}).(Identity)
	return v, ok
}
