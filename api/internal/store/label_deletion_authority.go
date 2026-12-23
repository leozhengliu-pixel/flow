package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// LabelDeletionAuthorization carries the admitted identity and route policy.
// Check receives only the current snapshot, including the effective team grants.
// Trusted store-only callers have no HTTP credential to hand off.
type LabelDeletionAuthorization struct {
	WorkspaceID, PrincipalID, RequesterID string
	SessionToken, SessionUserID           string
	TeamID                                string
	Key                                   *domain.APIKey
	Check                                 func(context.Context, domain.Bootstrap, IssueRecordAccess) error
}

type labelDeletionAuthorizationKey struct{}

func WithLabelDeletionAuthorization(ctx context.Context, request LabelDeletionAuthorization) context.Context {
	return context.WithValue(ctx, labelDeletionAuthorizationKey{}, request)
}

type labelPolicyVersion struct {
	workspace, id, epoch string
}

type labelDeletionProof struct {
	versions               []labelPolicyVersion
	session, sessionUserID string
	expires                time.Time
}

// Authorize after waiting for the deletion slot. Release the snapshot and its
// connection before attempting the write. A retry must still prove the same
// grant and cannot widen it by reusing the original request's access cache.
func (s *SQLiteStore) labelDeletionProof(ctx context.Context, workspace string) (*labelDeletionProof, error) {
	request, admitted := ctx.Value(labelDeletionAuthorizationKey{}).(LabelDeletionAuthorization)
	if !admitted {
		return nil, nil
	}
	actor, ok := actorFromContext(ctx)
	if !ok || actor.ID != request.PrincipalID || request.Check == nil ||
		request.SessionToken != "" && (request.SessionUserID == "" || request.SessionUserID != actor.ID && request.SessionUserID != request.RequesterID) {
		return nil, ErrAuthForbidden
	}
	read, err := s.BeginIssueReadSnapshot(ctx, workspace)
	if err != nil {
		return nil, err
	}
	defer read.Close()
	if read.workspaceID != request.WorkspaceID || read.epoch == "" {
		return nil, ErrAuthForbidden
	}
	p := &labelDeletionProof{
		versions:      []labelPolicyVersion{{workspace, read.workspaceID, read.epoch}},
		session:       request.SessionToken,
		sessionUserID: request.SessionUserID,
	}
	ctx = read.work.metadataOutputContext(read.Context())
	for _, id := range []string{actor.ID, request.RequesterID} {
		if id == "" {
			continue
		}
		data, access, err := s.IssueQueryAccess(ctx, workspace, id)
		if err != nil {
			return nil, err
		}
		if data.Viewer.ID != id || !data.Viewer.Active || data.Viewer.Deleted {
			return nil, ErrAuthForbidden
		}
		checkCtx := ctx
		if id == p.sessionUserID && p.session != "" {
			created, err := s.SessionCreatedAt(ctx, p.session)
			if err != nil {
				return nil, err
			}
			days := data.WorkspaceSettings.SessionDurationDays
			if days < 1 {
				days = 30
			}
			p.expires = created.Add(time.Duration(days) * 24 * time.Hour)
			// Policy loading has finished. Reuse its scratch for the provider
			// aggregate without waiting for another lease inside the snapshot.
			checkCtx = context.WithValue(ctx, metadataWorkLeaseKey{}, read.policyScratch)
		}
		if data.Viewer.App && request.TeamID != "" {
			// An installed application may still see previously public
			// teams. Intersect its scope with this snapshot's team policy.
			if err := read.checkLabelApplicationTeam(ctx, workspace, id, request.TeamID, data); err != nil {
				return nil, err
			}
		}
		if err := request.Check(checkCtx, data, access); err != nil {
			return nil, err
		}
	}
	if err := metadataOutputError(ctx); err != nil {
		return nil, err
	}
	if key := request.Key; key != nil {
		client := key.OAuthClientID
		if key.GrantType == "client_credentials" || key.GrantType == "developer_token" || strings.HasPrefix(client, "flow_client_") {
			// Registered clients can live in a different workspace. The
			// credential check and both versions use the same SQL snapshot.
			home, found, err := s.LookupOAuthApplicationHome(ctx, client)
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, ErrAuthForbidden
			}
			if home != workspace {
				stamp, epoch, err := s.accessStampAndEpoch(ctx, home)
				if err != nil {
					return nil, err
				}
				p.versions = append(p.versions, labelPolicyVersion{home, stamp.workspaceID, epoch})
				slices.SortFunc(p.versions, func(a, b labelPolicyVersion) int { return cmp.Compare(a.id, b.id) })
			}
		}
		if key.ExpiresAt != nil {
			p.expires = *key.ExpiresAt
		}
	}
	return p, nil
}

func (r *IssueReadSnapshot) checkLabelApplicationTeam(ctx context.Context, workspace, id, teamID string, data domain.Bootstrap) error {
	input, size, err := r.store.applicationInstallationInput(ctx, r.tx, id)
	if err != nil {
		return err
	}
	app := &ApplicationAccessRead{store: r.store}
	defer app.Close()
	if err := app.charge(ctx, 256<<10); err != nil {
		return err
	}
	if _, err := app.installation(ctx, input, size, "user"); err != nil {
		return err
	}
	installation := &app.Installation
	if !installation.Active || installation.WorkspaceKey != workspace || installation.UserID != id {
		return ErrAuthForbidden
	}
	installation.ResolveTeamAccess(data.Teams, data.TeamSettings)
	if !slices.Contains(installation.AccessTeamIDs(), teamID) {
		return ErrAuthForbidden
	}
	return nil
}

// lock holds the journal mode and the session until the deletion commits. It
// comes before the member's row and the label's.
func (p *labelDeletionProof) lock(ctx context.Context, a *smallRecordAttempt) error {
	if p == nil {
		return nil
	}
	if slices.ContainsFunc(p.versions, func(v labelPolicyVersion) bool { return !strings.Contains(v.epoch, ":revision:") }) {
		if err := lockDocumentJournalMode(ctx, a.tx); err != nil {
			return labelAuthorizationError(err)
		}
	}
	return p.checkSession(ctx, a)
}

func (p *labelDeletionProof) checkSession(ctx context.Context, a *smallRecordAttempt) error {
	if p.session == "" {
		return nil
	}
	if err := lockDocumentEditorSession(ctx, a.tx, p.session, p.sessionUserID); err != nil {
		return labelAuthorizationError(err)
	}
	return nil
}

// check runs before the commit and locks the policy epochs last. The session
// is already held, but it may have expired since.
func (p *labelDeletionProof) check(ctx context.Context, a *smallRecordAttempt) error {
	if p == nil {
		return nil
	}
	if err := p.checkSession(ctx, a); err != nil {
		return err
	}
	for _, v := range p.versions {
		if err := a.store.lockBodyPolicy(ctx, a.tx, v.workspace, v.epoch, a.shareLock); err != nil {
			return labelAuthorizationError(err)
		}
		stamp, epoch, err := a.store.accessStampAndEpochFrom(ctx, a.tx, v.workspace)
		if err != nil {
			return labelAuthorizationError(err)
		}
		if stamp.workspaceID != v.id || epoch != v.epoch {
			return ErrAuthForbidden
		}
	}
	if !p.expires.IsZero() && !p.expires.After(time.Now()) {
		return ErrAuthForbidden
	}
	return nil
}

func labelAuthorizationError(err error) error {
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrAuthExpired) || errors.Is(err, ErrAuthInvalid) || errors.Is(err, ErrResourceAccessChanged) {
		return ErrAuthForbidden
	}
	return PreWriteDatabaseError(err)
}
