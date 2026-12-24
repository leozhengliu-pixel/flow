package store

import (
	"context"
	"database/sql"
	"time"
)

// StreamSession names the session of an open stream in one workspace.
type StreamSession struct{ WorkspaceID, SessionHash, UserID string }

// SessionHash is the stored form of a session token.
func SessionHash(token string) string { return tokenHash(token) }

// ActiveStreamSession is what a workspace's sign-in rules judge a session by.
// Its role is empty when the account is no active member of the workspace.
type ActiveStreamSession struct {
	CreatedAt, ExpiresAt time.Time
	Role, WorkspaceKey   string
	Authentication       SessionAuthentication
}

const streamSessionChunk = 200

type StreamAccessEpoch struct{ WorkspaceKey, Epoch string }

type streamWorkspaceKey struct{}
type streamWorkspace struct{ key, id string }

// WithStreamWorkspace binds the existing projection reads to the opening
// workspace, including when the resident copy has yet to follow a rename.
func WithStreamWorkspace(ctx context.Context, key, id string) context.Context {
	return context.WithValue(ctx, streamWorkspaceKey{}, streamWorkspace{key, id})
}

func streamWorkspaceQuery(ctx context.Context, query string, args ...any) (string, []any) {
	if w, ok := ctx.Value(streamWorkspaceKey{}).(streamWorkspace); ok {
		query += ` AND EXISTS (SELECT 1 FROM workspace_states WHERE workspace_key=? AND workspace_id=?)`
		args = append(args, w.key, w.id)
	}
	return query, args
}

// AccessEpochs reads the access epoch of each workspace. Ending a session, a
// change to a membership or account and a change to a key all move it in the
// transaction that makes them, so an unchanged epoch keeps an earlier check
// of those rows. The result is empty while changes are not being recorded.
func (s *SQLiteStore) AccessEpochs(ctx context.Context, workspaceIDs []string) (map[string]StreamAccessEpoch, error) {
	epochs := map[string]StreamAccessEpoch{}
	if !s.RecordJournalReady() {
		return epochs, nil
	}
	ctx = s.db.withCriticalReads(ctx)
	for len(workspaceIDs) > 0 {
		chunk := workspaceIDs[:min(len(workspaceIDs), streamSessionChunk)]
		workspaceIDs = workspaceIDs[len(chunk):]
		in, args := bindList("w.workspace_id", chunk)
		rows, err := s.db.QueryContext(ctx, `SELECT w.workspace_id,w.workspace_key,j.generation,COALESCE(a.epoch,0) FROM workspace_states w CROSS JOIN record_journal_mode j
			LEFT JOIN workspace_authz_epochs a ON a.workspace_id=`+recordJournalIdentitySQL(s.dialect, "w.workspace_id")+` WHERE j.id=1 AND j.enabled=1 AND `+in, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, key, generation, epoch string
			if err = rows.Scan(&id, &key, &generation, &epoch); err != nil {
				break
			}
			epochs[id] = StreamAccessEpoch{key, generation + ":" + epoch}
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return epochs, nil
}

// ActiveStreamSessions returns the sessions that are signed in to an active
// account. A session that is missing from the result has ended.
func (s *SQLiteStore) ActiveStreamSessions(ctx context.Context, sessions []StreamSession) (map[StreamSession]ActiveStreamSession, error) {
	active := map[StreamSession]ActiveStreamSession{}
	ctx = s.db.withCriticalReads(ctx)
	hashes, seen := map[string][]string{}, map[StreamSession]bool{}
	for _, session := range sessions {
		if !seen[session] {
			seen[session] = true
			hashes[session.WorkspaceID] = append(hashes[session.WorkspaceID], session.SessionHash)
		}
	}
	for workspaceID, list := range hashes {
		for len(list) > 0 {
			chunk := list[:min(len(list), streamSessionChunk)]
			list = list[len(chunk):]
			in, args := bindList("s.token_hash", chunk)
			rows, err := s.db.QueryContext(ctx, `SELECT s.token_hash,s.user_id,s.created_at,s.expires_at,COALESCE(m.role,''),COALESCE(w.workspace_key,''),COALESCE(p.provider,'legacy'),COALESCE(p.issuer,''),p.mfa_verified_at FROM auth_sessions s
				JOIN auth_users u ON u.id=s.user_id AND u.active=1
				LEFT JOIN workspace_memberships m ON m.user_id=s.user_id AND m.status='active' AND m.workspace_id=?
				LEFT JOIN workspace_states w ON w.workspace_id=m.workspace_id
				LEFT JOIN auth_session_security p ON p.token_hash=s.token_hash WHERE `+in, append([]any{workspaceID}, args...)...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var created, expires string
				var verified sql.NullString
				var found ActiveStreamSession
				session := StreamSession{WorkspaceID: workspaceID}
				if err = rows.Scan(&session.SessionHash, &session.UserID, &created, &expires, &found.Role, &found.WorkspaceKey, &found.Authentication.Provider, &found.Authentication.Issuer, &verified); err != nil {
					break
				}
				var createdErr, expiresErr error
				found.CreatedAt, createdErr = time.Parse(time.RFC3339Nano, created)
				found.ExpiresAt, expiresErr = time.Parse(time.RFC3339Nano, expires)
				if at, verifiedErr := time.Parse(time.RFC3339Nano, verified.String); verified.Valid && verifiedErr == nil {
					found.Authentication.MFAVerifiedAt = &at
				}
				if createdErr == nil && expiresErr == nil && time.Now().Before(found.ExpiresAt) {
					active[session] = found
				}
			}
			if err == nil {
				err = rows.Err()
			}
			rows.Close()
			if err != nil {
				return nil, err
			}
		}
	}
	return active, nil
}
