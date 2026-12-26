package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"flow/api/internal/domain"
)

// ErrAttachmentPolicyChanged reports that some access policy of the workspace
// changed after the upload was authorized. A new project or cycle does that
// too, so the caller must evaluate access again before refusing. A caller that
// cannot do so treats it as ErrAuthForbidden.
var ErrAttachmentPolicyChanged = fmt.Errorf("the workspace access policy changed during the upload: %w", ErrAuthForbidden)

type attachmentAuthorityKey struct{}
type attachmentAuthority struct {
	workspaceID, userID, session string
	epoch                        string
	expires                      *time.Time
}

// WithDocumentAttachmentAuthority binds an upload to its original workspace.
// A session-backed upload also needs the original session through the commit.
func WithDocumentAttachmentAuthority(ctx context.Context, workspaceID, userID, session string) context.Context {
	return context.WithValue(ctx, attachmentAuthorityKey{}, attachmentAuthority{workspaceID: workspaceID, userID: userID, session: session})
}

func attachmentWriteAuthority(ctx context.Context, workspaceID string) (attachmentAuthority, error) {
	authority, bound := ctx.Value(attachmentAuthorityKey{}).(attachmentAuthority)
	if bound && (workspaceID == "" || workspaceID != authority.workspaceID) {
		return attachmentAuthority{}, ErrAuthForbidden
	}
	if authority.session != "" {
		actor, ok := actorFromContext(ctx)
		if !ok || actor.ID != authority.userID {
			return attachmentAuthority{}, ErrAuthForbidden
		}
	}
	return authority, nil
}

func checkAttachmentAuthority(ctx context.Context, tx *sqlTx, workspaceID string) error {
	authority, err := attachmentWriteAuthority(ctx, workspaceID)
	if err != nil || authority.session == "" {
		return err
	}
	err = lockDocumentEditorSession(ctx, tx, authority.session, authority.userID)
	if errors.Is(err, ErrAuthExpired) {
		return ErrAuthForbidden
	}
	return err
}

// WithAttachmentSessionPolicy binds the browser's authorization check and
// workspace-specific session deadline to the next write. Read the epoch before
// checking access; a later change is reported as ErrAttachmentPolicyChanged.
func WithAttachmentSessionPolicy(ctx context.Context, epoch string, expires time.Time) (context.Context, error) {
	a, ok := ctx.Value(attachmentAuthorityKey{}).(attachmentAuthority)
	if !ok || a.session == "" || a.workspaceID == "" || epoch == "" || !expires.After(time.Now()) {
		return nil, ErrAuthForbidden
	}
	a.epoch, a.expires = epoch, &expires
	return context.WithValue(ctx, attachmentAuthorityKey{}, a), nil
}

// WithAttachmentKeyEpoch carries the stamp read before validating a live
// API key. A later change is reported as ErrAttachmentPolicyChanged.
func WithAttachmentKeyEpoch(ctx context.Context, epoch string, expires *time.Time) (context.Context, error) {
	authority, ok := ctx.Value(attachmentAuthorityKey{}).(attachmentAuthority)
	if !ok || authority.workspaceID == "" || epoch == "" || authority.session != "" {
		return nil, ErrAuthForbidden
	}
	authority.epoch, authority.expires = epoch, expires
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
	return authority.checkPolicy(current)
}

func (authority attachmentAuthority) checkPolicy(current string) error {
	if authority.expires != nil && !authority.expires.After(time.Now()) {
		return ErrAuthForbidden
	}
	if current != authority.epoch {
		return ErrAttachmentPolicyChanged
	}
	return nil
}

// A legacy append may use a slug or an inline document. Lock the actual
// destination before policy validation. Rewriting the full image can also
// persist normalized permissions, so take the epoch exclusively up front.
func (s *SQLiteStore) lockFallbackAttachment(ctx context.Context, tx *sqlTx, workspace string, before, after *domain.Bootstrap) error {
	inline, err := metadataFieldStoredInline(ctx, tx, tx.dialect, workspace, "documents")
	if err != nil {
		return err
	}
	if inline {
		if err := lockRows(ctx, tx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=? FOR UPDATE", workspace); err != nil {
			return err
		}
	} else {
		var keys []RecordKey
		for i, doc := range after.Documents {
			if before != nil && i < len(before.Documents) && before.Documents[i].ID == doc.ID && len(before.Documents[i].Attachments) == len(doc.Attachments) {
				continue
			}
			keys = append(keys, RecordKey{"documents", doc.ID})
		}
		if _, err := lockRecordRows(ctx, tx, workspace, keys, true); err != nil {
			return err
		}
	}
	a := newSmallRecordAttempt(s, tx, nil, workspace, copyStamp{workspaceID: after.Workspace.ID}, nil)
	return a.lockAttachmentEpoch(ctx, a.lock, nil)
}
