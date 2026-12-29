package dbservice

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"time"
)

// identRe — allowed postgres identifiers we create (db names, usernames).
// Strict on purpose: combined with quoting below it makes DDL injection impossible.
var identRe = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

func ValidIdent(s string) bool { return identRe.MatchString(s) }

// SanitizeIdent derives a valid identifier from a display name (lowercase,
// non-alnum → underscore, digit-leading and empty results get a db_ prefix).
func SanitizeIdent(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '_':
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "db"
	}
	if out[0] >= '0' && out[0] <= '9' {
		out = "db_" + out
	}
	if len(out) > 63 {
		out = out[:63]
	}
	return out
}

// createDBSQL — the three provisioning statements, fed to psql via STDIN. Stdin
// (not -c) for two reasons: psql sends stdin statements one at a time (a multi-
// statement -c runs in one implicit transaction, and CREATE DATABASE refuses to
// run inside one), and the new user's password never appears in exec argv.
func createDBSQL(dbName, username, password string) string {
	return fmt.Sprintf("CREATE USER %q PASSWORD '%s';\nCREATE DATABASE %q OWNER %q;\nREVOKE CONNECT ON DATABASE %q FROM PUBLIC;\n",
		username, password, dbName, username, dbName)
}

// ErrObjectsExist means the server already has a database or a role with the
// name a new logical database would take, outside Krill's catalog (created by
// hand, restored from a dump, left over). Krill refuses rather than adopting
// or replacing it — and, above all, never drops it.
var ErrObjectsExist = errors.New("a database or role with this name already exists on the server")

// existsSQL fails (ON_ERROR_STOP) when either object already exists. The
// identifiers are validated by identRe, so embedding them in literals is safe.
func existsSQL(dbName, username string) string {
	return fmt.Sprintf("DO $krill$ BEGIN IF EXISTS (SELECT 1 FROM pg_database WHERE datname = '%s') OR EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%s') THEN RAISE EXCEPTION 'krill: objects exist'; END IF; END $krill$;\n", dbName, username)
}

func dropDBSQL(dbName, username string) string {
	return fmt.Sprintf("DROP DATABASE IF EXISTS %q WITH (FORCE);\nDROP USER IF EXISTS %q;\n", dbName, username)
}

// provisionCompensateTimeout bounds the compensating drop after a failed
// provisioning. Short: it is a couple of DDL statements against a container
// that was reachable moments ago.
const provisionCompensateTimeout = 30 * time.Second

// psqlExec runs statements as the instance superuser inside its container.
func (s *Service) psqlExec(ctx context.Context, inst Instance, sqlText string, out io.Writer) error {
	// -X: no psqlrc, so an image whose startup file turns on ECHO cannot put
	// the statements (and the passwords in them) into captured output.
	return s.engine.Exec(ctx, inst.AppName,
		[]string{"psql", "-X", "-v", "ON_ERROR_STOP=1", "-U", inst.Superuser, "-d", "postgres"},
		[]string{"PGPASSWORD=" + inst.SuperuserPassword},
		strings.NewReader(sqlText), out)
}

// InstanceRunning reports whether the instance's service has a running task.
// Engine-gated (nil engine → true) so nil-engine tests skip the liveness check,
// same convention as Engine.RegistryCheck.
func (s *Service) InstanceRunning(ctx context.Context, inst Instance) bool {
	if s.engine == nil {
		return true
	}
	st, err := s.engine.ServiceState(ctx, inst.AppName)
	return err == nil && st.Found && st.Running >= 1
}

// ProvisionLogicalDB creates the database + its owner user inside a running
// postgres instance. REVOKE CONNECT FROM PUBLIC isolates it from the instance's
// other users. A database or role that already exists on the server is
// refused first (ErrObjectsExist) and never touched. Only after that check,
// on a mid-way failure, a full drop (database then user, both IF EXISTS)
// compensates whichever objects this call created, so a retry is safe.
// Engine-gated (nil engine → no-op, tests only).
func (s *Service) ProvisionLogicalDB(ctx context.Context, inst Instance, ldb LogicalDB) error {
	if s.engine == nil {
		return nil
	}
	if !ValidIdent(ldb.DBName) || !ValidIdent(ldb.Username) {
		return fmt.Errorf("invalid db or user identifier")
	}
	if strings.ContainsAny(ldb.Password, "'\\") {
		return fmt.Errorf("generated password contains forbidden characters")
	}
	var buf bytes.Buffer
	// A collision must be found BEFORE anything is created: the compensating
	// drop below would otherwise delete a database that was never ours.
	if err := s.psqlExec(ctx, inst, existsSQL(ldb.DBName, ldb.Username), &buf); err != nil {
		// The real engine reports psql's stderr in the error, not in out.
		if strings.Contains(err.Error(), "krill: objects exist") || strings.Contains(buf.String(), "krill: objects exist") {
			return ErrObjectsExist
		}
		return fmt.Errorf("check database %s: %w: %s", ldb.DBName, err, strings.TrimSpace(buf.String()))
	}
	buf.Reset()
	if err := s.psqlExec(ctx, inst, createDBSQL(ldb.DBName, ldb.Username, ldb.Password), &buf); err != nil {
		// Compensation must cover all three DDL statements, not just CREATE USER:
		// a failure at REVOKE leaves both the user AND the database created, with
		// the user owning the database, so DROP USER alone fails (Postgres refuses
		// to drop a role that owns a database) and a retry would then fail forever
		// at CREATE USER. dropDBSQL runs DROP DATABASE before DROP USER (both IF
		// EXISTS, so it's still a no-op for failure points where objects were never
		// created), which is safe to compensate every failure point above.
		// Detached: the failure is often the context itself dying (an aborted
		// request, a timeout), and compensation riding that same context could
		// not run at all — leaving exactly the half-created state described
		// above, which no retry can recover from.
		cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), provisionCompensateTimeout)
		defer ccancel()
		if cerr := s.psqlExec(cctx, inst, dropDBSQL(ldb.DBName, ldb.Username), io.Discard); cerr != nil {
			slog.Error("logical db provisioning compensation failed — a half-created database/user may remain and block retries",
				"db_name", ldb.DBName, "user", ldb.Username, "err", cerr)
		}
		return fmt.Errorf("provision database %s: %w: %s", ldb.DBName, err, strings.TrimSpace(buf.String()))
	}
	return nil
}

// DropLogicalDB drops the database (terminating live connections) and its owner
// user. Engine-gated (nil engine → no-op, tests only).
func (s *Service) DropLogicalDB(ctx context.Context, inst Instance, ldb LogicalDB) error {
	if s.engine == nil {
		return nil
	}
	if !ValidIdent(ldb.DBName) || !ValidIdent(ldb.Username) {
		return fmt.Errorf("invalid db or user identifier")
	}
	var buf bytes.Buffer
	if err := s.psqlExec(ctx, inst, dropDBSQL(ldb.DBName, ldb.Username), &buf); err != nil {
		return fmt.Errorf("drop database %s: %w: %s", ldb.DBName, err, strings.TrimSpace(buf.String()))
	}
	return nil
}

// ConnStats is a read-only view of a Postgres server's connection budget and
// of what one logical database holds of it. Krill never terminates sessions:
// this only shows what to look at.
type ConnStats struct {
	Max           int `json:"max_connections"`
	Total         int `json:"total_connections"`
	Database      int `json:"database_connections"`
	Role          int `json:"role_connections"`
	IdleInTx      int `json:"idle_in_transaction"`
	OldestIdleTxS int `json:"oldest_idle_seconds"`
	AdvisoryLocks int `json:"advisory_locks"`
}

// connStatsSQL reads ConnStats in one row. dbName and user are validated
// identifiers (ValidIdent), so quoting them as literals is safe.
func connStatsSQL(dbName, user string) string {
	return fmt.Sprintf(`SELECT current_setting('max_connections')::int,
 (SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'client backend'),
 (SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'client backend' AND datname = '%[1]s'),
 (SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'client backend' AND usename = '%[2]s'),
 (SELECT count(*) FROM pg_stat_activity WHERE datname = '%[1]s' AND state = 'idle in transaction'),
 (SELECT coalesce(max(extract(epoch FROM now() - state_change))::int, 0) FROM pg_stat_activity WHERE datname = '%[1]s' AND state = 'idle in transaction'),
 (SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid WHERE l.locktype = 'advisory' AND l.granted AND a.datname = '%[1]s')
WHERE EXISTS (SELECT FROM pg_database WHERE datname = '%[1]s')
  AND EXISTS (SELECT FROM pg_roles WHERE rolname = '%[2]s');
`, dbName, user)
}

// ConnectionStats reads the server budget and the share one database uses.
func (s *Service) ConnectionStats(ctx context.Context, inst Instance, ldb LogicalDB) (ConnStats, error) {
	if s.engine == nil || inst.SuperuserPassword == "" || strings.ContainsAny(inst.SuperuserPassword, "\r\n\x00") {
		return ConnStats{}, errors.New("connection statistics unavailable")
	}
	if !ValidIdent(ldb.DBName) || !ValidIdent(ldb.Username) {
		return ConnStats{}, fmt.Errorf("invalid db or user identifier")
	}
	// Keep credentials out of the Docker exec configuration. Only the SQL
	// following the first line on stdin reaches psql.
	const script = `IFS= read -r PGPASSWORD || exit 1; export PGPASSWORD; exec psql -X -w -At -F ' ' -v ON_ERROR_STOP=1 -U "$1" -d postgres`
	var out bytes.Buffer
	err := s.engine.Exec(ctx, inst.AppName, []string{"sh", "-c", script, "sh", inst.Superuser}, nil,
		strings.NewReader(inst.SuperuserPassword+"\n"+connStatsSQL(ldb.DBName, ldb.Username)), &out)
	if err != nil {
		return ConnStats{}, errors.New("connection statistics unavailable")
	}
	return parseConnStats(out.String())
}

func parseConnStats(out string) (ConnStats, error) {
	var c ConnStats
	line := strings.TrimSpace(out)
	if i := strings.LastIndex(line, "\n"); i >= 0 {
		line = line[i+1:]
	}
	if _, err := fmt.Sscan(line, &c.Max, &c.Total, &c.Database, &c.Role, &c.IdleInTx, &c.OldestIdleTxS, &c.AdvisoryLocks); err != nil {
		return ConnStats{}, errors.New("invalid connection statistics")
	}
	return c, nil
}
