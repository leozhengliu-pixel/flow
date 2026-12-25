package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// This declaration belongs exclusively to the native HTTP callback. A generic
// MutateIssueCommentCreation caller cannot be assumed to have replayable output.
type nativeCommentSessionKey struct{}

var errCommentAudienceChanged = errors.New("comment requires notification history")

func commentOnlyActor(issue domain.Issue, viewer string) bool {
	return !slices.ContainsFunc(issue.SubscriberIDs, func(id string) bool { return id != viewer })
}

// nativeCommentContext selects the replayable, text-only HTTP callback using
// the existing authorization projection. Its audience is a routing hint. The
// full issue in the read transaction must independently pass the same test.
func (r *IssueWriteAuthorizationRead) nativeCommentContext(ctx context.Context, token, issue string, input domain.CommentCreateInput, multiple bool) context.Context {
	policy, ok := ctx.Value(commentCreationPolicyKey{}).(commentCreationPolicy)
	actor, hasActor := actorFromContext(ctx)
	if !ok || r == nil || r.commentPolicy == nil || policy != *r.commentPolicy || policy.issue != issue ||
		r.query.Summary || token == "" || !hasActor || actor.ID != policy.viewer || actor.App || actor.Via != nil ||
		strings.HasPrefix(actor.ID, "app_") || CommentCreationKey(ctx) != "" || ChatMutationKey(ctx) != "" ||
		input.ParentID != nil || input.BodyData != nil || input.AnchorID != "" || input.QuotedText != "" ||
		input.CreateAsUser != nil || input.DisplayIconURL != nil || strings.Contains(input.Body, "@") {
		return ctx
	}
	for _, header := range r.Data.Issues {
		if header.ID == issue && (multiple || commentOnlyActor(header, actor.ID)) {
			return context.WithValue(ctx, nativeCommentSessionKey{}, token)
		}
	}
	return ctx
}

func commentIssueVersion(ctx context.Context, tx *sqlTx, workspace, issue string) (int64, error) {
	var version int64
	var deleted int
	err := tx.QueryRowContext(ctx, `SELECT version,deleted FROM record_versions WHERE workspace_key=? AND field='issues' AND record_key=?`, workspace, issue).Scan(&version, &deleted)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (deleted != 0 || version <= 0) {
		return 0, ErrRecordJournalCoverage
	}
	return version, err
}

// Match the full preimage under the same physical row lock as the other issue
// writers. Keep both checks: the journal catches ABA, raw bytes catch changes
// not reflected in the issue's domain version.
func (s *SQLiteStore) lockCommentIssue(ctx context.Context, tx *sqlTx, policy commentCreationPolicy, stamp copyStamp, version int64, raw []byte) error {
	rows := s.newIssueMutationRows(tx, policy.workspace)
	defer rows.Close()
	rows.rawOnly = true
	current, err := rows.load(ctx, []string{policy.issue}, true)
	if err != nil {
		return err
	}
	if len(current) != 1 || !bytes.Equal(current[policy.issue].raw, raw) {
		return ErrConcurrentWrite
	}
	actual, err := commentIssueVersion(ctx, tx, policy.workspace, policy.issue)
	if err != nil {
		return err
	}
	if actual != version {
		return ErrConcurrentWrite
	}
	if err := s.checkCommentEpoch(ctx, tx, policy.workspaceID, policy.epoch, false, !policy.credential); err != nil {
		return err
	}
	live, err := readMetadataStampWithCoverage(ctx, tx, policy.workspace)
	if err != nil {
		return err
	}
	if live.workspaceID != policy.workspaceID {
		countCommentRefusal("workspace")
		return issuePointPolicyChanged(false)
	}
	if live != stamp {
		return errMutationCopyStale
	}
	return nil
}

var errCommentEpochChanged = issuePointPolicyChanged(false)

// CommentEpochChanged identifies the two rollback results of checkCommentEpoch.
func CommentEpochChanged(err error) bool {
	_, retry := err.(*NativeCommentRetry)
	return retry || err == errCommentEpochChanged
}

type nativeCommentRetryKey struct{}

// NativeCommentRetry reports a stale authorization before any persistent
// effect. A fresh authorization may spend only the unused mutation attempts.
type NativeCommentRetry struct{ remaining int }

func (*NativeCommentRetry) Error() string { return errCommentEpochChanged.Error() }
func (*NativeCommentRetry) Unwrap() error { return errCommentEpochChanged }
func (e *NativeCommentRetry) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, nativeCommentRetryKey{}, e)
}

// A cookie session (session) also accepts a SQLite epoch that only
// credentials moved since expected, as its authorization did.
func (s *SQLiteStore) checkCommentEpoch(ctx context.Context, tx *sqlTx, workspaceID, expected string, lock, session bool) error {
	var epoch string
	var err error
	if lock && tx.dialect != "sqlite" {
		// Like the session writer, read the journal generation without
		// taking a journal-mode lock after the issue and its content.
		epoch, err = lockAuthzEpochRow(ctx, tx, workspaceID, authzEpochShared)
	} else {
		epoch, err = readAuthzEpoch(ctx, tx, workspaceID)
	}
	if err != nil {
		return beforeCommitReadError(ctx, err)
	}
	if epoch != expected && !(session && s.dialect == "sqlite" && readSQLiteSessionPolicyEpoch(ctx, tx, workspaceID, expected) == epoch) {
		if lock {
			countCommentRefusal("epochLocked")
		} else {
			countCommentRefusal("epochSnapshot")
		}
		return errCommentEpochChanged
	}
	return nil
}

// lockCommentSession holds the author's account and session until the
// transaction ends and returns when the session ends by itself. Call it before
// any other row lock: a logout holds the session when it moves the epoch.
func (s *SQLiteStore) lockCommentSession(ctx context.Context, tx *sqlTx, workspace, session, viewer string) (time.Time, error) {
	var active int
	err := tx.QueryRowContext(ctx, `SELECT active FROM auth_users WHERE id=?`+s.documentBodyReadLock(), viewer).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) || err == nil && active != 1 {
		countCommentRefusal("session")
		return time.Time{}, ErrAuthForbidden
	}
	if err != nil {
		return time.Time{}, err
	}
	deadline, err := lockSessionLifetime(ctx, tx, workspace, session, viewer)
	if errors.Is(err, ErrAuthExpired) {
		countCommentRefusal("session")
		return time.Time{}, ErrAuthForbidden
	}
	return deadline, err
}
