package store

import (
	"context"
	"errors"
	"time"
)

type attachmentAuthorityKey struct{}
type attachmentAuthority struct {
	workspaceID, userID, session string
	epoch                        string
	expires                      *time.Time
	inheritedScope               bool
}

// WithDocumentAttachmentAuthority binds an upload to its original workspace.
// A session-backed upload also needs the original session through the commit.
func WithDocumentAttachmentAuthority(ctx context.Context, workspaceID, userID, session string) context.Context {
	return context.WithValue(ctx, attachmentAuthorityKey{}, attachmentAuthority{workspaceID: workspaceID, userID: userID, session: session})
}

func checkAttachmentAuthority(ctx context.Context, tx *sqlTx, workspaceID string) error {
	authority, bound := ctx.Value(attachmentAuthorityKey{}).(attachmentAuthority)
	if !bound {
		return nil
	}
	if workspaceID == "" || workspaceID != authority.workspaceID {
		return ErrAuthForbidden
	}
	if authority.session == "" {
		return nil
	}
	actor, ok := actorFromContext(ctx)
	if !ok || actor.ID != authority.userID {
		return ErrAuthForbidden
	}
	err := lockDocumentEditorSession(ctx, tx, authority.session, actor.ID)
	if errors.Is(err, ErrAuthExpired) {
		return ErrAuthForbidden
	}
	return err
}

// WithAttachmentSessionPolicy binds the browser's authorization check and
// workspace-specific session deadline to every subsequent write attempt.
func WithAttachmentSessionPolicy(ctx context.Context, epoch string, expires time.Time) (context.Context, error) {
	a, ok := ctx.Value(attachmentAuthorityKey{}).(attachmentAuthority)
	if !ok || a.session == "" || a.workspaceID == "" || epoch == "" || !expires.After(time.Now()) {
		return nil, ErrAuthForbidden
	}
	a.epoch, a.expires = epoch, &expires
	return context.WithValue(ctx, attachmentAuthorityKey{}, a), nil
}

// WithAttachmentKeyEpoch carries the stamp read before validating a live
// API key. The same stamp must survive every write attempt.
func WithAttachmentKeyEpoch(ctx context.Context, epoch string, expires *time.Time, inheritedScope bool) (context.Context, error) {
	authority, ok := ctx.Value(attachmentAuthorityKey{}).(attachmentAuthority)
	if !ok || authority.workspaceID == "" || epoch == "" || authority.session != "" {
		return nil, ErrAuthForbidden
	}
	authority.epoch, authority.expires, authority.inheritedScope = epoch, expires, inheritedScope
	return context.WithValue(ctx, attachmentAuthorityKey{}, authority), nil
}

func (s *SQLiteStore) checkAttachmentPolicyEpoch(ctx context.Context, tx *sqlTx, workspace string, locked bool) error {
	authority, _ := ctx.Value(attachmentAuthorityKey{}).(attachmentAuthority)
	if authority.epoch == "" {
		return nil
	}
	if !locked {
		if lock := s.documentBodyReadLock(); lock != "" {
			if err := s.lockDocumentBodyEpoch(ctx, tx, workspace, authority.epoch, lock); err != nil {
				return err
			}
		}
	}
	current, err := s.documentBodySocketEpoch(ctx, tx, workspace)
	if err != nil {
		return err
	}
	if current != authority.epoch || authority.expires != nil && !authority.expires.After(time.Now()) {
		return ErrAuthForbidden
	}
	return nil
}
