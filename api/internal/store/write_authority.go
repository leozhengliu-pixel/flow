package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// WriteAuthority is what an admitted write was authorized with, read from the
// one SQL snapshot that also supplied its policy. Every revocation moves an
// epoch in its own transaction: sessions, keys, members, teams and settings
// that of the workspace, a foreign OAuth registration that of its home. Only
// the clock ends an authority without a statement, hence the deadline.
type WriteAuthority struct {
	workspace, workspaceID, actor, epoch string
	homeID, homeEpoch                    string
	deadline                             time.Time // Zero when nothing expires.
}

type writeAuthorityKey struct{}

// WithWriteAuthority hands the authority to the writer. It outlives the snapshot.
func WithWriteAuthority(ctx context.Context, authority *WriteAuthority) context.Context {
	return context.WithValue(ctx, writeAuthorityKey{}, authority)
}

func writeAuthorityFrom(ctx context.Context) *WriteAuthority {
	authority, _ := ctx.Value(writeAuthorityKey{}).(*WriteAuthority)
	return authority
}

// WriteAuthority reads the lifetime of the credential inside the snapshot: a
// session by its token with the workspace's session duration, or an API key.
// The caller still checks the live credential after End.
func (r *IssueReadSnapshot) WriteAuthority(actor, token string, duration time.Duration, key *domain.APIKey) (*WriteAuthority, error) {
	if r.tx == nil || actor == "" || (token == "") == (key == nil) {
		return nil, ErrAuthForbidden
	}
	binding, _ := r.ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	authority := &WriteAuthority{workspace: binding.workspace, workspaceID: r.workspaceID, actor: actor, epoch: r.epoch}
	if key == nil {
		hash := tokenHash(token)
		state := r.store.pinnedSnapshotState(r.ctx, binding.workspace, r.workspaceID)
		created, expires, ok := state.sessionFor(hash, actor)
		var err error
		if !ok || state.tx != r.tx {
			err = r.tx.QueryRowContext(r.ctx, `SELECT created_at,expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?`, hash, actor).Scan(&created, &expires)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrAuthForbidden
		}
		if err != nil {
			return nil, err
		}
		if authority.deadline, err = sessionDeadline(created, expires, duration); err != nil {
			return nil, ErrAuthForbidden
		}
		return authority, nil
	}
	if key.ExpiresAt != nil {
		authority.deadline = *key.ExpiresAt
	}
	if key.GrantType != "client_credentials" && key.GrantType != "developer_token" && !strings.HasPrefix(key.OAuthClientID, "flow_client_") {
		return authority, nil
	}
	home, found, err := r.store.LookupOAuthApplicationHome(r.ctx, key.OAuthClientID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrAuthForbidden
	}
	if home == authority.workspace {
		return authority, nil
	}
	stamp, err := readMetadataStamp(r.ctx, r.tx, home)
	if err != nil {
		return nil, err
	}
	authority.homeID = stamp.workspaceID
	authority.homeEpoch, err = readAuthzEpoch(r.ctx, r.tx, stamp.workspaceID)
	return authority, err
}

// CheckDeadline refuses a credential that has run out since the snapshot.
func (a *WriteAuthority) CheckDeadline() error {
	if !a.deadline.IsZero() && !time.Now().Before(a.deadline) {
		return ErrAuthForbidden
	}
	return nil
}

func sessionDeadline(created, expires string, duration time.Duration) (time.Time, error) {
	from, err := time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return time.Time{}, err
	}
	until, err := time.Parse(time.RFC3339Nano, expires)
	if limit := from.Add(duration); limit.Before(until) {
		until = limit
	}
	return until, err
}

// errSessionWorkspaceMissing means the session row exists but the workspace
// does not. The returned deadline is then the session's own expiry.
var errSessionWorkspaceMissing = fmt.Errorf("%w: workspace not found", ErrAuthExpired)

// lockSessionLifetime holds a browser session's row until the transaction ends
// and returns when the session runs out: at its own expiry, or when it reaches
// the workspace's session duration, whichever is first. ErrAuthExpired reports
// a session that is gone, another user's or already over.
//
// Call it once, before any record, issue or epoch lock. The clock moves on
// while the transaction works, so compare the returned time again just before
// commit instead of locking the row a second time. A change of the duration
// setting moves the workspace's epoch, which the caller checks.
func lockSessionLifetime(ctx context.Context, tx *sqlTx, workspace, token, userID string) (time.Time, error) {
	return lockSessionLifetimeCached(ctx, tx, workspace, token, userID, 0, false)
}

func lockSessionLifetimeCached(ctx context.Context, tx *sqlTx, workspace, token, userID string, cachedDays int, useCached bool) (time.Time, error) {
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR SHARE"
	}
	var created, expires string
	err := tx.QueryRowContext(ctx, `SELECT created_at,expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?`+lock, tokenHash(token), userID).Scan(&created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, ErrAuthExpired
	}
	if err != nil {
		return time.Time{}, err
	}
	// An installed editor also locks the settings version and epoch. Confirm
	// an apparent expiry against SQL in case the duration was extended.
	if useCached {
		if cachedDays < 1 {
			cachedDays = 30
		}
		if deadline, err := sessionDeadline(created, expires, time.Duration(cachedDays)*24*time.Hour); err == nil && sessionDurationNow(ctx).Before(deadline) {
			return deadline, nil
		}
	}
	// The root holds the setting only while its collection is not split.
	var split, inline sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT r.data,CASE WHEN r.data IS NULL THEN `+journalPolicyExtract(tx.dialect, "w.data", "workspaceSettings.sessionDurationDays")+` END
		FROM workspace_states w LEFT JOIN workspace_metadata_records r ON r.workspace_key=w.workspace_key
		AND r.field='workspaceSettings' AND r.record_key='sessionDurationDays' WHERE w.workspace_key=?`, workspace).Scan(&split, &inline)
	if errors.Is(err, sql.ErrNoRows) {
		// A malformed expiry leaves a zero deadline and counts as expired.
		until, _ := time.Parse(time.RFC3339Nano, expires)
		return until, errSessionWorkspaceMissing
	}
	if err != nil {
		return time.Time{}, err
	}
	days := 0
	if stored := cmp.Or(split.String, inline.String); stored != "" && stored != "null" {
		if days, err = strconv.Atoi(stored); err != nil {
			return time.Time{}, err
		}
	}
	if days < 1 {
		days = 30
	}
	deadline, err := sessionDeadline(created, expires, time.Duration(days)*24*time.Hour)
	if err != nil || !sessionDurationNow(ctx).Before(deadline) {
		return time.Time{}, ErrAuthExpired
	}
	return deadline, nil
}

// lockWriteAuthority holds the authority until the transaction ends. Call it
// after every row lock and before the event insert, with authzEpochExclusive
// when a statement of the transaction can move the epoch, and then before that
// statement. ErrResourceAccessChanged asks for a new admission after rollback;
// ErrAuthForbidden is final.
func (s *SQLiteStore) lockWriteAuthority(ctx context.Context, tx *sqlTx, authority *WriteAuthority, mode authzEpochLock) error {
	if authority == nil || tx.database != s.db {
		return ErrAuthForbidden
	}
	type policy struct {
		id, epoch string
		mode      authzEpochLock
	}
	policies := []policy{{authority.workspaceID, authority.epoch, mode}}
	if authority.homeID != "" && authority.homeID != authority.workspaceID {
		policies = append(policies, policy{authority.homeID, authority.homeEpoch, authzEpochShared})
		slices.SortFunc(policies, func(a, b policy) int { return cmp.Compare(a.id, b.id) })
	}
	for _, p := range policies {
		var current string
		var err error
		if s.dialect == "sqlite" {
			current, err = readAuthzEpoch(ctx, tx, p.id)
			err = beforeCommitReadError(ctx, err)
		} else {
			current, err = lockAuthzEpochRow(ctx, tx, p.id, p.mode)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAuthForbidden
		}
		if err != nil {
			return err
		}
		if current != p.epoch {
			return ErrResourceAccessChanged
		}
	}
	return authority.CheckDeadline()
}

// lockAuthzEpochRow locks the epoch and returns what readAuthzEpoch would read
// after it. The subqueries take no lock.
func lockAuthzEpochRow(ctx context.Context, tx *sqlTx, workspaceID string, mode authzEpochLock) (string, error) {
	tx.metadataRootNoWait = true
	query := `SELECT epoch,(SELECT generation FROM record_journal_mode WHERE id=1),(SELECT enabled FROM record_journal_mode WHERE id=1),
		(SELECT COUNT(*) FROM workspace_states WHERE workspace_id=?) FROM workspace_authz_epochs WHERE workspace_id=?` + authzEpochLockClause(tx.dialect, mode)
	var epoch int64
	var generation sql.NullString
	var enabled sql.NullInt64
	var workspaces int
	scan := func() error {
		return tx.QueryRowContext(ctx, query, workspaceID, workspaceID).Scan(&epoch, &generation, &enabled, &workspaces)
	}
	err := scan()
	if errors.Is(err, sql.ErrNoRows) {
		const create = "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT DO NOTHING"
		if mode == authzEpochSharedNoWait && tx.dialect != "sqlite" {
			// INSERT has no NOWAIT. Release every Pulse lock first and
			// bound a concurrent first insert, then recheck the winner.
			if err := tx.Rollback(); err != nil {
				return "", err
			}
			short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
			if _, err := tx.database.ExecContext(short, create, workspaceID); err != nil && short.Err() == nil {
				return "", err
			}
			return "", ErrConcurrentWrite
		}
		// A missing row cannot be locked. Create it, then lock the winner's.
		if _, err = tx.ExecContext(ctx, `INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT(workspace_id) DO UPDATE SET epoch=workspace_authz_epochs.epoch`, workspaceID); err == nil {
			err = scan()
		}
	}
	if err != nil {
		return "", err
	}
	if workspaces == 0 || !generation.Valid {
		return "", sql.ErrNoRows
	}
	if enabled.Int64 == 0 {
		return "", ErrRecordJournalUnavailable
	}
	return generation.String + ":" + strconv.FormatInt(epoch, 10), nil
}
