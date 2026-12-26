package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestNativeCommentSnapshot(t *testing.T) {
	testNativeCommentSnapshot(t, "unrelated", "target", "revoked", "audience", "preimages", "epoch")
}

func TestNativeCommentSessionDeadline(t *testing.T) {
	testNativeCommentSnapshot(t, "current", "deadline")
}

func testNativeCommentSnapshot(t *testing.T, scenarios ...string) {
	t.Helper()
	for _, scenario := range scenarios {
		run := func(t *testing.T) {
			f := journalScaleDatabase(t)
			ws, actor := f.data.Workspace.URLKey, f.data.Viewer
			_, session, err := f.createSession(t.Context(), actor)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			target := domain.Issue{ID: idgen.New("discussion-"), Title: "Target", Version: 1, Number: 1, Identifier: "DISC-1",
				Team: f.data.Teams[0], Creator: actor, CreatedAt: now, UpdatedAt: now, SubscriberIDs: []string{actor.ID}}
			other := target
			other.ID, other.Number, other.Identifier = idgen.New("discussion-"), 2, "DISC-2"
			if scenario == "audience" {
				target.SubscriberIDs = append(target.SubscriberIDs, "other-recipient")
			}
			if err := f.ImportIssues(t.Context(), ws, []domain.Issue{target, other}); err != nil {
				t.Fatal(err)
			}
			if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
				t.Fatalf("prepare: %+v %v", report, err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			var deadline time.Time
			if scenario == "deadline" {
				deadline = time.Now().Add(1500 * time.Millisecond)
				if _, err := f.db.ExecContext(t.Context(), "UPDATE auth_sessions SET expires_at=? WHERE token_hash=?", formatStoredTime(deadline), tokenHash(session)); err != nil {
					t.Fatal(err)
				}
			}
			_, access, err := view.IssueQueryAccess(t.Context(), ws, actor.ID)
			if err != nil {
				t.Fatal(err)
			}
			ctx := ContextWithActor(scaleResourceOutputContext(t), actor)
			read, err := view.BeginIssueWriteAuthorizationRead(ctx, actor.ID, nil, IssueWriteAuthorizationRequest{
				Query: IssueRecordQuery{Workspace: ws, Access: &access}, IDs: []string{target.ID}, CommentCreationIssueID: target.ID,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			ctx, err = read.Context(ctx)
			if err != nil {
				t.Fatal(err)
			}
			input := domain.CommentCreateInput{Body: "Native top level comment"}
			// A nonexistent session exercises the final check independently
			// of any epoch changes caused by Logout.
			if scenario == "missingSession" {
				session = "absent-session"
			}
			declared := read.nativeCommentContext(ctx, session, target.ID, input, false)
			if scenario == "audience" {
				if declared.Value(nativeCommentSessionKey{}) != nil {
					t.Fatal("another subscriber needs the full notification writer")
				}
				return
			}
			if declared.Value(nativeCommentSessionKey{}) == nil {
				t.Fatal("eligible actor-only request did not select snapshot")
			}
			for _, excluded := range []domain.CommentCreateInput{
				{Body: "@recipient"}, {Body: "Rich", BodyData: map[string]any{}}, {Body: "Reply", ParentID: &target.ID},
				{Body: "Anchor", AnchorID: "a"}, {Body: "Quote", QuotedText: "quoted"},
			} {
				if read.nativeCommentContext(ctx, session, target.ID, excluded, false).Value(nativeCommentSessionKey{}) != nil {
					t.Fatal("non-plain input selected snapshot")
				}
			}
			if scenario == "preimages" {
				testNativeCommentPreimages(t, view, *read.commentPolicy)
				return
			}
			head, err := view.WorkspaceChangeHead(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			var hooks []domain.DomainEvent
			var realtime []domain.RealtimeEvent
			view.SetWebhookSink(func(_ string, event domain.DomainEvent) { hooks = append(hooks, event) })
			view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { realtime = append(realtime, event) })
			// Even on network databases a leaked preparation snapshot must
			// prevent the probe from acquiring the sole connection.
			f.db.SetMaxOpenConns(1)
			defer f.db.SetMaxOpenConns(4)
			calls := 0
			payload := map[string]string{"body": input.Body}
			var staged bool
			var combined atomic.Bool
			declared = WithSQLStatementObserver(declared, func(query string) {
				if scenario == "deadline" && strings.HasPrefix(query, "INSERT INTO domain_events") {
					crossWriteDeadline(t, deadline)
					staged = true
				}
				if strings.HasPrefix(query, "SELECT "+metadataStampColumns+", (") && strings.Contains(query, "record_journal_coverage") {
					combined.Store(true)
				}
			})
			err = view.MutateIssueCommentCreation(declared, ws, target.ID, input, payload, func(data *domain.Bootstrap) error {
				calls++
				if calls == 1 && combined.Load() != (f.dialect == "mysql" || f.dialect == "postgres") {
					t.Fatalf("unexpected stamp and coverage query before comment callback: combined=%v", combined.Load())
				}
				if !view.writeMu.TryLock() {
					t.Fatal("callback still holds the process write lock")
				}
				view.writeMu.Unlock()
				probe, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				var one int
				if err := view.db.QueryRowContext(probe, "SELECT 1").Scan(&one); err != nil || one != 1 {
					t.Fatalf("callback still holds a connection: %v", err)
				}
				if len(data.Issues) != 1 || data.Issues[0].ID != target.ID {
					t.Fatal("unexpected callback preimage")
				}
				if calls == 1 {
					switch scenario {
					case "epoch":
						advanceCommentEpoch(t, probe, f)
					case "revoked":
						if err := f.Logout(probe, session); err != nil {
							t.Fatal(err)
						}
					case "unrelated", "target":
						changed := other
						if scenario == "target" {
							changed = target
						}
						changed.Title = "Peer edit"
						if err := f.ImportIssues(probe, ws, []domain.Issue{changed}); err != nil {
							t.Fatal(err)
						}
					}
				} else if data.Issues[0].Title != "Peer edit" {
					t.Fatal("retry reused a stale issue")
				}
				id := fmt.Sprintf("comment_snapshot_%d", calls)
				payload["commentId"] = id
				data.Comments[target.ID] = []domain.Comment{{ID: id, Body: input.Body, Version: 1, User: actor, CreatedAt: now}}
				RecordIssueActivity(data, target.ID, domain.ActivityEvent{ID: "activity_" + id, Type: "comment.created",
					Actor: actor, Metadata: map[string]string{"commentId": id}, CreatedAt: now})
				return nil
			})
			want, wantCalls := 1, 1
			if scenario == "epoch" {
				var retry *NativeCommentRetry
				if !errors.Is(err, ErrResourceAccessChanged) || errors.As(err, &retry) {
					t.Fatalf("unexpected generic callback epoch error: %T %v", err, err)
				}
			}
			if scenario == "deadline" && !staged {
				t.Fatalf("comment did not reach the event insert: %v", err)
			}
			if scenario == "revoked" || scenario == "epoch" || scenario == "missingSession" || scenario == "deadline" {
				want = 0
				if !errors.Is(err, ErrAuthForbidden) || len(hooks) != 0 || len(realtime) != 0 {
					t.Fatalf("invalidated authorization committed or published: %v", err)
				}
				if after, e := view.WorkspaceChangeHead(ctx, ws); e != nil || head != after {
					t.Fatalf("invalidated authorization changed head %d -> %d: %v", head, after, e)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if scenario == "target" {
					wantCalls = 2
				}
				checkDiscussionWriterCommit(t, view, ws, head, hooks, realtime, "comment.created", target.ID, actor.ID, []string{"comment.created"})
			}
			if calls != wantCalls {
				t.Fatalf("callbacks=%d want %d", calls, wantCalls)
			}
			for _, kind := range []string{"comment", "activity"} {
				var count int
				var id string
				err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*), COALESCE(MAX(id),'') FROM workspace_content_records
					WHERE workspace_key=? AND resource_id=? AND kind=?`, ws, target.ID, kind).Scan(&count, &id)
				expected := payload["commentId"]
				if kind == "activity" {
					expected = "activity_" + expected
				}
				if err != nil || count != want || want == 1 && id != expected {
					t.Fatalf("stored %s count=%d id=%q want=%d: %v", kind, count, id, want, err)
				}
			}
		}
		t.Run(scenario, func(t *testing.T) {
			if scenario == "deadline" {
				synctest.Test(t, run)
				return
			}
			run(t)
		})
	}
}

// Feed deliberately outdated candidates to one fixed committed row. Each
// test changes exactly one coordinate without tampering with the journal.
func testNativeCommentPreimages(t *testing.T, s *SQLiteStore, policy commentCreationPolicy) {
	t.Helper()
	ctx := t.Context()
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stamp, err := readMetadataStampWithCoverage(ctx, tx, policy.workspace)
	if err != nil {
		t.Fatal(err)
	}
	version, err := commentIssueVersion(ctx, tx, policy.workspace, policy.issue)
	if err != nil {
		t.Fatal(err)
	}
	var body []byte
	if err := tx.QueryRowContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND id=?`, policy.workspace, policy.issue).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if err := s.lockCommentIssue(ctx, tx, policy, stamp, version, append(body, ' '), nil); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("same record version, changed bytes: %v", err)
	}
	if err := s.lockCommentIssue(ctx, tx, policy, stamp, version-1, body, nil); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("same bytes, changed record version: %v", err)
	}
	if err := s.lockCommentIssue(ctx, tx, policy, stamp, version, body, nil); err != nil {
		t.Fatal(err)
	}
}

func advanceCommentEpoch(t *testing.T, ctx context.Context, f scaleFixture) {
	t.Helper()
	if _, err := f.db.ExecContext(ctx, "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT DO NOTHING", f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
}

func TestNativeCommentEpochRetry(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, actor := f.data.Workspace.URLKey, f.data.Viewer
	_, session, err := f.createSession(t.Context(), actor)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	target := domain.Issue{ID: idgen.New("discussion-"), Title: "Target", Version: 1, Number: 1, Identifier: "DISC-1",
		Team: f.data.Teams[0], Creator: actor, CreatedAt: now, UpdatedAt: now, SubscriberIDs: []string{actor.ID}}
	if err := f.ImportIssues(t.Context(), ws, []domain.Issue{target}); err != nil {
		t.Fatal(err)
	}
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare: %+v %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	head, err := view.WorkspaceChangeHead(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	before := businessRows(t, view, ws, target.ID)
	events := eventIDs(t, view, ws)
	published := 0
	view.SetWebhookSink(func(string, domain.DomainEvent) { published++ })
	view.SetRealtimeSink(func(string, domain.RealtimeEvent) { published++ })
	input := domain.CommentCreateInput{Body: "Plain top level comment"}

	// Rebuild authorization for each pass. Only the mutation attempt budget
	// travels across the handoff, never an old policy or a prepared comment.
	run := func(t *testing.T, retry *NativeCommentRetry, conflicts int, outcome string) *NativeCommentRetry {
		t.Helper()
		_, access, err := view.IssueQueryAccess(t.Context(), ws, actor.ID)
		if err != nil {
			t.Fatal(err)
		}
		var releases []func()
		ctx := WithMetadataOutputOwner(ContextWithActor(t.Context(), actor), func(release func()) bool {
			releases = append(releases, release)
			return true
		})
		defer func() {
			for i := len(releases) - 1; i >= 0; i-- {
				releases[i]()
			}
		}()
		read, err := view.BeginIssueWriteAuthorizationRead(ctx, actor.ID, nil, IssueWriteAuthorizationRequest{
			Query: IssueRecordQuery{Workspace: ws, Access: &access}, IDs: []string{target.ID}, CommentCreationIssueID: target.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		ctx, err = read.Context(ctx)
		if err != nil {
			t.Fatal(err)
		}
		token := session
		if outcome == "session" {
			token = "absent-session"
		}
		ctx, ok := read.WithNativeCommentNotifications(ctx, token, target.ID, input, func(*domain.Bootstrap) {
			t.Fatal("unexpected notification merge for actor-only comment")
		})
		if !ok {
			t.Fatal("native comment declaration refused")
		}
		if retry != nil {
			ctx = retry.Context(ctx)
		}
		calls := 0
		payload := map[string]string{"body": input.Body}
		err = view.MutateIssueCommentCreation(ctx, ws, target.ID, input, payload, func(data *domain.Bootstrap) error {
			calls++
			if calls <= conflicts {
				return ErrConcurrentWrite
			}
			id := fmt.Sprintf("comment_pending_%d", calls)
			payload["commentId"] = id
			data.Comments[target.ID] = []domain.Comment{{ID: id, Body: input.Body, Version: 1, User: actor, CreatedAt: now}}
			RecordIssueActivity(data, target.ID, domain.ActivityEvent{ID: "activity_" + id, Type: "comment.created",
				Actor: actor, Metadata: map[string]string{"commentId": id}, CreatedAt: now})
			switch outcome {
			case "epoch":
				// Last action before the writer reacquires the issue row.
				probe, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				advanceCommentEpoch(t, probe, f)
			case "denied":
				// Same public error chain as an epoch mismatch.
				return issuePointPolicyChanged(false)
			}
			return nil
		})
		wantCalls, wantErr := conflicts+1, ErrAuthForbidden
		if outcome == "exhausted" {
			wantCalls, wantErr = conflicts, ErrConcurrentWrite
		}
		if calls != wantCalls || !errors.Is(err, wantErr) {
			t.Fatalf("%s callbacks=%d want %d, error=%v want %v", outcome, calls, wantCalls, err, wantErr)
		}
		if outcome == "epoch" && !errors.Is(err, ErrResourceAccessChanged) {
			t.Fatalf("lost epoch change: %v", err)
		}
		if after, e := view.WorkspaceChangeHead(t.Context(), ws); e != nil || after != head || published != 0 ||
			!reflect.DeepEqual(events, eventIDs(t, view, ws)) || !reflect.DeepEqual(before, businessRows(t, view, ws, target.ID)) {
			t.Fatalf("%s persisted or published: head=%d->%d published=%d err=%v", outcome, head, after, published, e)
		}
		if outcome == "epoch" && retry == nil && calls < fullMutationAttempts {
			next, ok := err.(*NativeCommentRetry)
			if !ok || next.remaining != fullMutationAttempts-calls {
				t.Fatalf("expected retry with %d attempts left, got %T %v", fullMutationAttempts-calls, err, err)
			}
			return next
		}
		var unexpected *NativeCommentRetry
		if errors.As(err, &unexpected) {
			t.Fatalf("%s issued another retry after %d callbacks", outcome, calls)
		}
		return nil
	}

	t.Run("secondEpoch", func(t *testing.T) {
		retry := run(t, nil, 1, "epoch")
		run(t, retry, 0, "epoch")
	})
	t.Run("sharedAttempts", func(t *testing.T) {
		retry := run(t, nil, 1, "epoch")
		run(t, retry, fullMutationAttempts-2, "exhausted")
	})
	t.Run("lastAttempt", func(t *testing.T) { run(t, nil, fullMutationAttempts-1, "epoch") })
	t.Run("callbackDenial", func(t *testing.T) { run(t, nil, 0, "denied") })
	t.Run("invalidSession", func(t *testing.T) { run(t, nil, 0, "session") })
}

// The final policy check follows issue and content locks. Only the
// workspace epoch must stay locked through commit.
func TestCommentPolicyLock(t *testing.T) {
	f, _, _ := lockOrderFixture(t)
	ctx := t.Context()
	wid := f.data.Workspace.ID
	epoch, err := f.AuthzEpoch(ctx, wid)
	if err != nil || epoch == "" {
		t.Fatalf("policy: %v", err)
	}
	tx := beginFenceTx(t, f.SQLiteStore)
	if err := f.checkCommentEpoch(ctx, tx, wid, epoch, true, false); err != nil {
		t.Fatal(err)
	}
	if f.dialect == "sqlite" {
		return
	}
	peer := beginFenceTx(t, f.SQLiteStore)
	if err := lockRows(ctx, peer, "SELECT id FROM record_journal_mode WHERE id=1 FOR UPDATE NOWAIT"); err != nil {
		t.Fatalf("comment held journal mode: %v", err)
	}
	row := epochRow(f)
	err = lockRows(ctx, peer, row.query+" FOR UPDATE NOWAIT", row.args...)
	if !databaseLockWait(err) && DatabaseErrorCode(err) != "mysql_3572" {
		t.Fatalf("expected policy lock: %v", err)
	}
}
