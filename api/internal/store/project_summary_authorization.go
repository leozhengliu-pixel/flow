package store

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/telemetry"
)

// ValidateSummarySession rechecks an ordinary browser session after End.
// As in ReadMemberJournalStamp, use one statement for one live observation.
// The old sequence established epoch(t1) and session(t2) with t1 <= t2.
// A single snapshot supplies both at t1 == t2. This proof is for admission
// only: the writer still rechecks grants and locks the session at commit.
//
// Only add unique point lookups to the session read. No project, membership
// or workspace policy payload is read on the session pool. LEFT JOIN keeps
// the epoch error ahead of a concurrent logout, as in Validate.
func (r *IssueReadSnapshot) ValidateSummarySession(token, userID string) error {
	if r.tx != nil {
		return ErrRecordJournalUnavailable
	}
	if token == "" || userID == "" || strings.HasPrefix(userID, "app_") {
		return ErrAuthForbidden
	}
	s := r.store
	if !s.RecordJournalReady() {
		return ErrRecordJournalUnavailable
	}
	ctx, err := s.LiveEventContext(r.live)
	if err != nil {
		return err
	}
	var workspaceID, generation string
	var number int64
	var enabled int
	var owner, expiry sql.NullString
	var active sql.NullInt64
	err = s.db.scanAuthorizationRow(s.db.withCriticalReads(ctx), s.db, telemetry.AuthorizationEpoch, telemetry.PresenceAccessStamp,
		`SELECT w.workspace_id,m.generation,m.enabled,COALESCE(a.epoch,0),s.user_id,s.expires_at,u.active
		FROM workspace_states w CROSS JOIN record_journal_mode m
		LEFT JOIN workspace_authz_epochs a ON a.workspace_id=`+recordJournalIdentitySQL(s.dialect, "w.workspace_id")+`
		LEFT JOIN auth_sessions s ON s.token_hash=?
		LEFT JOIN auth_users u ON u.id=s.user_id
		WHERE w.workspace_id=? AND m.id=1`,
		[]any{tokenHash(token), r.workspaceID}, &workspaceID, &generation, &enabled, &number, &owner, &expiry, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAuthForbidden
	}
	if err != nil {
		return err
	}
	if enabled == 0 {
		return ErrRecordJournalUnavailable
	}
	if workspaceID != r.workspaceID || generation+":"+strconv.FormatInt(number, 10) != r.epoch {
		return ErrResourceAccessChanged
	}
	expires, err := time.Parse(time.RFC3339Nano, expiry.String)
	if err != nil || time.Now().After(expires) || owner.String != userID || active.Int64 != 1 {
		return ErrAuthForbidden
	}
	return nil
}
