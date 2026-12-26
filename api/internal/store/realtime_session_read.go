package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/telemetry"
)

// RealtimeSubscriptionHead reads the cursor after registration and before
// session validation. Keep the short pool selection local to this point read.
func (s *SQLiteStore) RealtimeSubscriptionHead(ctx context.Context, workspaceID string) (int64, error) {
	return s.WorkspaceChangeHeadByID(s.db.withCriticalReads(ctx), workspaceID)
}

// RealtimePolicyContext lends the ended snapshot's scratch to the live
// provider check. The caller must finish the check before Close.
func (r *IssueReadSnapshot) RealtimePolicyContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, metadataWorkLeaseKey{}, r.policyScratch)
}

// ValidateRealtimeSession combines SessionValid and ValidateMember for a
// browser handshake after End. Observe both at one instant, after registering
// the subscriber and filtering its roster. Only unique point lookups join the
// session read. The stream cursor was sampled separately at registration.
func (r *IssueReadSnapshot) ValidateRealtimeSession(ctx context.Context, workspace, token, userID string) error {
	if r.tx != nil || r.ctx == nil {
		return ErrPeerSnapshotRequired
	}
	if token == "" || userID == "" || strings.HasPrefix(userID, "app_") {
		return ErrAuthForbidden
	}
	s := r.store
	if !s.RecordJournalReady() {
		return ErrRecordJournalUnavailable
	}
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return err
	}
	var owner, expiry, id, generation string
	var number int64
	err = scanPresenceRow(s.db.withCriticalReads(ctx), s.db, telemetry.PresenceAccessStamp,
		`SELECT s.user_id,s.expires_at,w.workspace_id,j.generation,COALESCE(a.epoch,0)
		FROM auth_sessions s
		JOIN auth_users u ON u.id=s.user_id
		JOIN workspace_states w ON w.workspace_key=?
		JOIN workspace_memberships m ON m.workspace_id=w.workspace_id AND m.user_id=u.id
		JOIN record_journal_mode j ON j.id=1 AND j.enabled=1
		LEFT JOIN workspace_authz_epochs a ON a.workspace_id=`+recordJournalIdentitySQL(s.dialect, "w.workspace_id")+`
		WHERE s.token_hash=? AND m.status='active' AND u.active=1 AND u.deleted_at IS NULL`,
		[]any{workspace, tokenHash(token)}, &owner, &expiry, &id, &generation, &number)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAuthForbidden
	}
	if err != nil {
		return err
	}
	// Credential and membership failures take precedence over an epoch
	// change, including a logout or suspension during registration.
	expires, err := time.Parse(time.RFC3339Nano, expiry)
	if err != nil || time.Now().After(expires) || owner != userID || id != r.workspaceID {
		return ErrAuthForbidden
	}
	if generation+":"+strconv.FormatInt(number, 10) != r.epoch {
		return ErrResourceAccessChanged
	}
	return nil
}

// ValidateMember ties the original policy to the current workspace key,
// membership and journal generation in one live read after End.
func (r *IssueReadSnapshot) ValidateMember(workspace, viewer string) error {
	if r.tx != nil || r.ctx == nil {
		return ErrPeerSnapshotRequired
	}
	id, epoch, _, err := r.store.ReadMemberJournalStamp(r.live, workspace, viewer)
	if err != nil {
		return err
	}
	if id != r.workspaceID {
		return ErrAuthForbidden
	}
	if epoch != r.epoch || epoch == "" {
		return ErrResourceAccessChanged
	}
	return nil
}

// InstalledEventVersion is for projections which still combine resident
// policy with installed records. WorkspacePeerState permits either one to
// establish freshness. Here both must agree, before and after projection.
func (s *SQLiteStore) InstalledEventVersion(ctx context.Context, workspace, id string) (EventSourceVersion, string, error) {
	version, epoch, err := s.RealtimeSourceVersionAndEpoch(ctx, workspace)
	if err != nil {
		return EventSourceVersion{}, "", err
	}
	if version.WorkspaceID != id || id == "" {
		return EventSourceVersion{}, "", ErrAuthForbidden
	}
	resident := s.metadataResidency
	if resident == nil || epoch == "" {
		return EventSourceVersion{}, "", ErrEventAccessStale
	}
	want := copyStamp{workspaceID: id, revision: version.Metadata}
	resident.mu.Lock()
	source := resident.logical[workspace]
	exact := resident.stamps[workspace] == want && source != nil && !source.behind.Load() && source.Stamp() == want
	resident.mu.Unlock()
	if !exact {
		return EventSourceVersion{}, "", ErrEventAccessStale
	}
	return version, epoch, nil
}
