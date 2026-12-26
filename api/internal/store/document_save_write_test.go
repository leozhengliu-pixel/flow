package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestDocumentPointFallbackReasons(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, ref := f.data.Workspace.URLKey, "document_point_00"
	seedDocumentPointDocuments(t, f, time.Now().UTC())
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "document.test.seed", "", nil, func(data *domain.Bootstrap) error {
		data.Documents[0].IssueID = "old-issue-link"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := documentPointView(t, f)
	pointSource := func(t *testing.T, edit func(*domain.Bootstrap)) *SQLiteStore {
		t.Helper()
		data, ok := f.BootstrapFor(workspace)
		if !ok {
			t.Fatal("missing fixture workspace")
		}
		previous, err := view.retainMetadataLogicalSource(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { view.installMetadataLogicalSource(workspace, previous) })
		edit(&data)
		source, err := captureMetadataLogicalSource(t.Context(), data, previous.Stamp())
		if err != nil {
			t.Fatal(err)
		}
		view.installMetadataLogicalSource(workspace, source)
		return view
	}
	for _, test := range []struct {
		name        string
		reason      string
		payload     any
		editorSave  bool
		wantErr     error
		callbackErr error
		setup       func(*testing.T) *SQLiteStore
		prepare     func(context.Context, *documentUpdateImageProfile) context.Context
		mutate      func(*domain.Bootstrap)
	}{
		{name: "bounded metadata unavailable", setup: func(*testing.T) *SQLiteStore { return f.coldReceiver() }},
		{name: "generation stamp unknown", setup: func(t *testing.T) *SQLiteStore {
			source := view.metadataResidency.logical[workspace]
			source.behind.Store(true)
			t.Cleanup(func() { source.behind.Store(false) })
			return view
		}},
		{name: "workspace identity", setup: func(t *testing.T) *SQLiteStore {
			return pointSource(t, func(data *domain.Bootstrap) { data.Workspace.ID += "-wrong" })
		}},
		{name: "display refresh pending", setup: func(t *testing.T) *SQLiteStore {
			return pointSource(t, func(data *domain.Bootstrap) {
				data.Projects = []domain.Project{{ID: "stale-display", Creator: &domain.User{ID: data.Viewer.ID, Name: "Old display"}}}
			})
		}},
		{name: "content display refresh pending", setup: func(t *testing.T) *SQLiteStore {
			const notice = "point-display-notice"
			tx, err := f.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			stale := domain.Notification{ID: notice, SourceID: ref, Actor: domain.User{ID: f.data.Viewer.ID, Name: "Old display"}}
			if err := writeContentRecord(t.Context(), tx, workspace, "notification", ref, stale); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := f.db.ExecContext(context.Background(), `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND id=?`, workspace, notice); err != nil {
					t.Error(err)
				}
			})
			return view
		}},
		{name: "document stored more than once", setup: func(t *testing.T) *SQLiteStore {
			return pointSource(t, func(data *domain.Bootstrap) { data.Documents = append(data.Documents, data.Documents[0]) })
		}, mutate: func(data *domain.Bootstrap) {
			data.Documents[0].Title = "Changed"
		}},
		{name: "output work budget", editorSave: true, wantErr: ErrMetadataWorkBudget, setup: func(t *testing.T) *SQLiteStore {
			t.Cleanup(view.SetMetadataWorkLimitForTesting(1024))
			return view
		}},
		{name: "point input coverage", editorSave: true, wantErr: ErrBoundedMetadataCoverage, prepare: func(ctx context.Context, _ *documentUpdateImageProfile) context.Context {
			return WithMetadataOutputOwner(ctx, func(func()) bool { return false })
		}},
		{name: "record journal coverage", editorSave: true, wantErr: ErrRecordJournalCoverage, callbackErr: ErrRecordJournalCoverage},
		{name: "record journal unavailable", reason: "record journal coverage", editorSave: true, wantErr: ErrRecordJournalUnavailable, callbackErr: ErrRecordJournalUnavailable},
		{name: "spool contention", editorSave: true, wantErr: ErrRecordSpoolContended, callbackErr: ErrRecordSpoolContended},
		{name: "document transaction deadline", editorSave: true, wantErr: ErrDatabaseWriteBusy, callbackErr: errDocumentSaveDeadline},
		{name: "database lock wait", editorSave: true, wantErr: ErrDatabaseWriteBusy, callbackErr: ErrDatabaseWriteBusy},
		{name: "explicit issue scope", prepare: func(ctx context.Context, p *documentUpdateImageProfile) context.Context {
			p.scope.IssueIDs = []string{"old-issue-link"}
			return ctx
		}},
		{name: "timestamp operation", prepare: func(ctx context.Context, _ *documentUpdateImageProfile) context.Context {
			return context.WithValue(ctx, metadataTimestampOperationKey{}, true)
		}},
		{name: "linked issue scope", prepare: func(ctx context.Context, p *documentUpdateImageProfile) context.Context {
			p.request.ReadExistingIssue = true
			return ctx
		}},
		{name: "actor differs from its stored user", prepare: func(ctx context.Context, _ *documentUpdateImageProfile) context.Context {
			actor := f.data.Viewer
			actor.Name += " (changed)"
			return ContextWithActor(ctx, actor)
		}},
		{name: "former-member lookup", reason: "callback read a lookup", mutate: func(data *domain.Bootstrap) {
			_ = data.FormerMembers()
		}},
		{name: "collaboration lookup", reason: "callback read a lookup", mutate: func(data *domain.Bootstrap) {
			_, _ = data.CollaborationUpdates(ref)
		}},
		{name: "favorites changed", mutate: func(data *domain.Bootstrap) {
			data.Favorites = append(data.Favorites, domain.Favorite{ID: "test-favorite"})
		}},
		{name: "content rows changed by callback", mutate: func(data *domain.Bootstrap) {
			data.Notifications = append(data.Notifications, domain.Notification{ID: "test-notice"})
		}},
		{name: "records beside the document changed", mutate: func(data *domain.Bootstrap) {
			data.Comments = map[string][]domain.Comment{ref: {{ID: "test-comment"}}}
		}},
		{name: "no record changed"},
		{name: "large document save", payload: strings.Repeat("x", packedFullDocumentMin),
			mutate: func(data *domain.Bootstrap) { data.Documents[0].Title = "Changed" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := view
			if test.setup != nil {
				repo = test.setup(t)
			}
			if test.name == "large document save" && !repo.db.canPackFullDocument() {
				t.Skip("packed full document writer requires SQLite")
			}
			if test.editorSave {
				repo.metadataResidency.requireCoverage = true
				t.Cleanup(func() { repo.metadataResidency.requireCoverage = false })
			}
			ctx, trace := newMutationTrace(withMutationAggregateID(t.Context(), ref), time.Now())
			var closers []func()
			ctx = WithMetadataOutputOwner(ctx, func(close func()) bool {
				closers = append(closers, close)
				return true
			})
			defer func() {
				for _, close := range closers {
					close()
				}
			}()
			profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: test.editorSave}}
			attemptCtx := ctx
			if test.prepare != nil {
				attemptCtx = test.prepare(ctx, profile)
			}
			outcome := &residentWriteOutcome{}
			handled, err := repo.writeResidentDocument(attemptCtx, workspace, "document.updated", test.payload, profile, func(data *domain.Bootstrap) (string, error) {
				if test.mutate != nil {
					test.mutate(data)
				}
				return ref, test.callbackErr
			}, false, outcome)
			label := strings.ReplaceAll(firstNonEmptyString(test.reason, test.name), " ", "-")
			if handled != test.editorSave || outcome.written || !errors.Is(err, test.wantErr) || trace.fallbackReason != label ||
				len(trace.stages) == 0 || trace.stages[len(trace.stages)-1].name != "fallback:"+label || trace.lockHeld != 0 {
				t.Fatalf("handled=%v written=%v reason=%s stages=%v err=%v", handled, outcome.written, trace.fallbackReason, trace.stages, err)
			}
		})
	}
}

func TestDocumentSaveRejectsRevokedSessionBeforeCommit(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, ref := f.data.Workspace.URLKey, "document_point_00"
	seedDocumentPointDocuments(t, f, time.Now().UTC())
	_, token, err := f.Login(t.Context(), f.data.Viewer.Email, "p09-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	view := documentPointView(t, f)
	view.metadataResidency.requireCoverage = true
	ctx, trace := newMutationTrace(ContextWithActor(t.Context(), f.data.Viewer), time.Now())
	ctx = WithDocumentUpdateWrite(ctx, DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, EditorSessionToken: token})
	ctx = WithMutationScope(ctx, MutationScope{Resources: []string{ref}})
	ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
	t.Cleanup(SetResidentWriteBeforeCommitForTesting(func() {
		if err := f.Logout(t.Context(), token); err != nil {
			t.Fatal(err)
		}
	}))
	err = view.MutateWorkspace(ctx, workspace, "document.updated", ref, nil, func(data *domain.Bootstrap) error {
		data.Documents[0].Title = "Must not persist"
		return nil
	})
	if !errors.Is(err, ErrAuthExpired) || trace.lockHeld != 0 {
		t.Fatalf("lock=%s err=%v stages=%v", trace.lockHeld, err, trace.stages)
	}
}

func TestDocumentPointStoredRowFallbackReasons(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, ref := f.data.Workspace.URLKey, "document_point_00"
	seedDocumentPointDocuments(t, f, time.Now().UTC())
	data, found := f.BootstrapFor(workspace)
	if !found || len(data.Documents) == 0 || data.Documents[0].ID != ref {
		t.Fatal("missing fixture document")
	}
	base := data.Documents[0]
	ours := base
	ours.Title = "Our new title"
	for _, test := range []struct {
		reason, field, id string
		stored            func() any
	}{
		{reason: "record not rebased by row", field: "unknown", id: ref},
		{reason: "record row missing", field: "documents", id: "missing-row"},
		{reason: "record conflicts with its stored row", field: "documents", id: ref, stored: func() any {
			theirs := base
			theirs.Title = "Their new title"
			return theirs
		}},
		{reason: "large document row", field: "documents", id: ref, stored: func() any {
			large := base
			large.Content = strings.Repeat("x", packedFullDocumentMin)
			return large
		}},
		{reason: "document body stored in chunks", field: "documents", id: ref, stored: func() any {
			return map[string]any{packedDocumentMarker: domain.ContentRef{Key: packedDocumentKey + strings.Repeat("0", 64), Size: packedDocumentMin}, "id": ref}
		}},
	} {
		t.Run(test.reason, func(t *testing.T) {
			if test.reason == "large document row" && !f.db.canPackFullDocument() {
				t.Skip("packed full document writer requires SQLite")
			}
			ctx := t.Context()
			tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if test.stored != nil {
				raw, err := json.Marshal(test.stored())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`, raw, workspace, test.field, test.id); err != nil {
					t.Fatal(err)
				}
			}
			edit := residentDocumentEdit{store: f.SQLiteStore, workspace: workspace}
			change := residentRecordChange{field: test.field, id: test.id, before: base, after: ours}
			err = edit.rebaseRecord(ctx, tx, newIssueReferences(data), &change)
			if reason, ok := residentFallbackReason(err); !ok || reason != test.reason {
				t.Fatalf("got %v, want fallback reason %q", err, test.reason)
			}
		})
	}
}

func TestDocumentPointConcurrentFallbackReasons(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, ref := f.data.Workspace.URLKey, "document_point_00"
	seedDocumentPointDocuments(t, f, time.Now().UTC())
	advanceStamp := func(t *testing.T) {
		t.Helper()
		if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind=?`, workspace, cacheKindMetadata); err != nil {
			t.Fatal(err)
		}
	}
	writeNotice := func(t *testing.T) {
		t.Helper()
		ctx := t.Context()
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		item := domain.Notification{ID: "point-race-notice", SourceID: ref, Actor: f.data.Viewer, CreatedAt: time.Now().UTC()}
		if err := writeContentRecord(ctx, tx, workspace, "notification", ref, item); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := f.db.ExecContext(context.Background(), `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND id=?`, workspace, item.ID); err != nil {
				t.Error(err)
			}
		})
	}
	for _, test := range []struct {
		reason       string
		before       func(*testing.T)
		beforeCommit func(*testing.T)
		optimistic   bool
		replace      bool
		unchanged    bool
		removeNotice bool
	}{
		{reason: "generation changed during the callback", before: advanceStamp, unchanged: true},
		{reason: "stored stamp moved before the rebase", before: advanceStamp},
		{reason: "generation replaced before the lock", replace: true},
		{reason: "content rows changed", beforeCommit: writeNotice, optimistic: true},
		{reason: "notification rows removed", removeNotice: true, optimistic: true},
	} {
		t.Run(test.reason, func(t *testing.T) {
			view := documentPointView(t, f)
			optimistic := test.optimistic
			view.metadataResidency.requireCoverage = optimistic
			ctx, trace := newMutationTrace(withMutationAggregateID(t.Context(), ref), time.Now())
			ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
			request := DocumentUpdateWriteRequest{Ref: ref, EditorSave: optimistic}
			if test.before != nil && optimistic {
				request.PrepareEditorSave = func(context.Context, domain.Bootstrap, string) error {
					test.before(t)
					return nil
				}
			}
			if test.removeNotice {
				writeNotice(t)
			}
			edit := residentDocumentEdit{store: view, workspace: workspace, eventType: "document.updated", optimistic: optimistic,
				profile: &documentUpdateImageProfile{request: request, scope: MutationScope{Resources: []string{ref}}}}
			defer edit.release()
			err := edit.prepare(ctx, nil, func(data *domain.Bootstrap) (string, error) {
				if test.before != nil && !optimistic {
					test.before(t)
				}
				if test.unchanged {
					return ref, ErrNoMutation
				}
				data.Documents[0].Title = "Must not persist"
				if test.removeNotice {
					data.Notifications = nil
				} else if test.reason == "content rows changed" {
					data.Notifications = append(data.Notifications, domain.Notification{ID: "point-callback-notice", SourceID: ref})
				}
				return ref, nil
			}, false)
			outcome := &residentWriteOutcome{}
			if err == nil {
				if test.replace {
					next, err := cloneMetadataLogicalSnapshot(ctx, edit.stored)
					if err != nil {
						t.Fatal(err)
					}
					view.installMetadataLogicalSource(workspace, next)
				}
				if test.beforeCommit != nil {
					test.beforeCommit(t)
				}
				err = edit.commit(ctx, outcome)
			}
			if reason, ok := residentFallbackReason(err); !ok || reason != test.reason || outcome.written || optimistic && trace.lockHeld != 0 {
				t.Fatalf("got %v, want fallback reason %q, lock=%s written=%v", err, test.reason, trace.lockHeld, outcome.written)
			}
		})
	}
}

func TestDocumentSaveRechecksCollaborationLookupsBeforeCommit(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, ref := f.data.Workspace.URLKey, "document_point_00"
	seedDocumentPointDocuments(t, f, time.Now().UTC())
	view := documentPointView(t, f)
	view.metadataResidency.requireCoverage = true
	ctx, trace := newMutationTrace(withMutationAggregateID(t.Context(), ref), time.Now())
	ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
	profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}}
	commits, reads := 0, 0
	defer SetResidentWriteBeforeCommitForTesting(func() {
		commits++
		if commits == 1 {
			// Slow initial preparation must not consume the conflict retry window.
			time.Sleep(documentSaveRetryWindow)
			update := DocumentCollaborationUpdate{ID: "new-point-lookup", DocumentID: ref, Data: []byte{0, 0}, CreatedAt: time.Now().UTC()}
			if inserted, err := view.AppendDocumentCollaborationUpdate(t.Context(), workspace, update); err != nil || !inserted {
				t.Fatalf("append update: inserted=%v err=%v", inserted, err)
			}
		}
	})()
	outcome := &residentWriteOutcome{}
	handled, err := view.writeResidentDocument(ctx, workspace, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
		updates, _ := data.CollaborationUpdates(ref)
		if len(updates) != reads {
			t.Fatalf("callback %d saw %d updates", reads, len(updates))
		}
		reads++
		data.Documents[0].Title = "Validated in the new snapshot"
		return ref, nil
	}, false, outcome)
	if !handled || !outcome.written || err != nil || commits != 2 || reads != 2 || trace.fallbackReason != "callback-lookups-changed" || trace.lockHeld != 0 {
		t.Fatalf("handled=%v written=%v err=%v commits=%d reads=%d reason=%s lock=%s", handled, outcome.written, err, commits, reads, trace.fallbackReason, trace.lockHeld)
	}
}

func TestDocumentSaveIgnoresOtherDocumentRevision(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, ref := f.data.Workspace.URLKey, "document_point_00"
	seedDocumentPointDocuments(t, f, time.Now().UTC())
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	ctx := WithMetadataOutputOwner(withMutationAggregateID(t.Context(), ref), func(close func()) bool { t.Cleanup(close); return true })
	profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}}
	attempts := 0
	defer SetResidentWriteBeforeCommitForTesting(func() {
		attempts++
		// Change only the peer row. A full fixture rewrite also persists
		// synthesized permissions and legitimately advances the policy epoch.
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		const other = "document_point_01"
		var raw []byte
		if err := tx.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", workspace, other).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var peer domain.Document
		if err := json.Unmarshal(raw, &peer); err != nil {
			t.Fatal(err)
		}
		peer.Title += " edited by peer"
		journalScalePut(t, tx, workspace, "documents", other, peer)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})()
	outcome := &residentWriteOutcome{}
	handled, err := view.writeResidentDocument(ctx, workspace, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
		data.Documents[0].Title = "Saved after revision races"
		return ref, nil
	}, false, outcome)
	if !handled || !outcome.written || err != nil || attempts != 1 {
		t.Fatalf("handled=%v written=%v attempts=%d err=%v", handled, outcome.written, attempts, err)
	}
}

func TestDocumentSaveRetriesSlowRevisionRaces(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, ref := f.data.Workspace.URLKey, "document_point_00"
	seedDocumentPointDocuments(t, f, time.Now().UTC())
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	ctx := WithMetadataOutputOwner(withMutationAggregateID(t.Context(), ref), func(close func()) bool { t.Cleanup(close); return true })
	profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}}
	attempts := 0
	defer SetResidentWriteBeforeCommitForTesting(func() {
		attempts++
		if attempts > 2 {
			return
		}
		if attempts == 2 {
			time.Sleep(documentSaveRetryWindow)
		}
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "document.test.peer", "", nil, func(data *domain.Bootstrap) error {
			data.Documents[0].Title += " edited by peer"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})()
	outcome := &residentWriteOutcome{}
	handled, err := view.writeResidentDocument(ctx, workspace, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
		if n := strings.Count(data.Documents[0].Title, " edited by peer"); n != attempts {
			t.Fatalf("saw %d peer edits after %d commits", n, attempts)
		}
		data.Documents[0].Title = "Saved after revision races"
		return ref, nil
	}, false, outcome)
	if !handled || !outcome.written || err != nil || attempts != 3 {
		t.Fatalf("handled=%v written=%v attempts=%d err=%v", handled, outcome.written, attempts, err)
	}
}

func TestDocumentSaveMissingInstalledSourceRefusesScopedWriter(t *testing.T) {
	f := newKeptIndexFixture(t)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	checkDocumentSaveSource(t, ctx, f.view, f.ws, "ci-doc-2", true)
	f.view.releaseMetadataLogicalSources()
	// SQL supplies the point inputs without handing off to a scoped writer.
	checkDocumentSaveSource(t, ctx, f.view, f.ws, "ci-doc-2", false)
}

func TestDocumentSaveMySQLCommitAllowsJournalLatency(t *testing.T) {
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") != "mysql" {
		t.Skip("requires MySQL")
	}
	for _, tc := range []struct {
		name         string
		wantAttempts int
	}{
		{"bounded journal latency", 1},
		{"two deadlines before commit", 3},
	} {
		t.Run(tc.name, withSavePeerClock(true, func(t *testing.T) {
			f := journalScaleDatabase(t)
			workspace, ref := f.data.Workspace.URLKey, "document_point_00"
			seedDocumentPointDocuments(t, f, time.Now().UTC())
			view := documentPointView(t, f)
			view.metadataResidency.requireCoverage = true
			ctx := withMutationAggregateID(t.Context(), ref)
			ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
			profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}}
			attempts, commits := 0, 0
			f.db.commitHooks.Store(&commitHooks{
				beforeCommit: func(tx *sqlTx) {
					if tx.metadataCommitStamps[workspace] == nil {
						return
					}
					attempts++
					if attempts < tc.wantAttempts {
						<-tx.context().Done()
					} else if tc.wantAttempts == 1 {
						time.Sleep(documentSaveCommitLimit)
					}
				},
				afterCommit: func(tx *sqlTx) {
					if tx.metadataCommitStamps[workspace] != nil {
						commits++
					}
				},
			})
			t.Cleanup(func() { f.db.commitHooks.Store(nil) })
			outcome := &residentWriteOutcome{}
			handled, err := view.writeResidentDocument(ctx, workspace, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
				data.Documents[0].Title = tc.name
				return ref, nil
			}, false, outcome)
			if !handled || !outcome.written || err != nil || attempts != tc.wantAttempts || commits != 1 {
				t.Fatalf("handled=%v written=%v attempts=%d commits=%d err=%v", handled, outcome.written, attempts, commits, err)
			}
		}))
	}
}

func TestDocumentSaveStaleInstalledSourceRefusesScopedWriter(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, ref := f.data.Workspace.URLKey, "document_point_00"
	seedDocumentPointDocuments(t, f, time.Now().UTC())
	view := documentPointView(t, f)
	view.metadataResidency.requireCoverage = true
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
	}
	incremental := coldIncrementalReloadedView(t, f, workspace)
	forgetColdPublications(view.metadataResidency, workspace)
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "document.test.peer", "", nil, func(data *domain.Bootstrap) error {
		data.Documents[0].Title = "Peer title"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx, trace := newMutationTrace(t.Context(), time.Now())
	ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
	staleProfile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref}}
	handled, err := view.writeResidentDocument(ctx, workspace, "document.updated", nil, staleProfile, func(*domain.Bootstrap) (string, error) {
		t.Fatal("callback used stale metadata")
		return "", nil
	}, false, &residentWriteOutcome{})
	if handled || err != nil || trace.fallbackReason != "generation-behind-the-stored-stamp" || trace.lockHeld != 0 {
		t.Fatalf("handled=%v reason=%s lock=%v err=%v", handled, trace.fallbackReason, trace.lockHeld, err)
	}
	profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}}
	t.Run("retry the changed document only", func(t *testing.T) {
		ctx := withMutationAggregateID(t.Context(), ref)
		ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
		outcome := &residentWriteOutcome{}
		calls := 0
		wantTitle := "Peer title"
		defer SetResidentWriteBeforeCommitForTesting(func() {
			if calls != 1 {
				return
			}
			wantTitle = "Another peer title"
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "document.test.peer", "", nil, func(data *domain.Bootstrap) error {
				data.Documents[0].Title = wantTitle
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})()
		handled, err := incremental.writeResidentDocument(ctx, workspace, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
			calls++
			if data.Documents[0].Title != wantTitle {
				t.Fatalf("callback saw title %q, want %q", data.Documents[0].Title, wantTitle)
			}
			data.Documents[0].Title = "Editor title"
			return ref, nil
		}, false, outcome)
		if !handled || !outcome.written || err != nil || calls != 2 {
			t.Fatalf("handled=%v written=%v callbacks=%d err=%v", handled, outcome.written, calls, err)
		}
	})
}

func TestDocumentSaveRechecksMembershipBeforeCommit(t *testing.T) {
	t.Run("SQL", func(t *testing.T) { checkSaveMembership(t, false) })
	t.Run("copy", func(t *testing.T) { checkSaveMembership(t, true) })
}

func checkSaveMembership(t *testing.T, installed bool) {
	f := journalScaleDatabase(t)
	workspace, ref := f.data.Workspace.URLKey, "document_point_00"
	member, _, err := f.Register(t.Context(), "Editor", workspace+"-point-editor@example.test", "fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.EraseAccount(t.Context(), member.ID); err != nil {
			t.Error(err)
		}
	}()
	if err := f.EnsureWorkspaceMembership(t.Context(), f.data.Workspace.ID, member.ID); err != nil {
		t.Fatal(err)
	}
	seedDocumentPointDocuments(t, f, time.Now().UTC())
	view := documentPointView(t, f)
	view.metadataResidency.requireCoverage = true
	ctx, trace := newMutationTrace(ContextWithActor(t.Context(), member), time.Now())
	ctx = WithDocumentUpdateWrite(ctx, DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, InstalledCopy: installed})
	ctx = WithMutationScope(ctx, MutationScope{Resources: []string{ref}})
	var closers []func()
	ctx = WithMetadataOutputOwner(ctx, func(close func()) bool {
		closers = append(closers, close)
		return true
	})
	defer func() {
		for _, close := range closers {
			close()
		}
	}()
	before := ResidentWriteStatsForTesting()["installed-copy.used"]
	commits := 0
	defer SetResidentWriteBeforeCommitForTesting(func() {
		commits++
		if commits == 1 {
			if err := f.RemoveMember(t.Context(), f.data.Workspace.ID, member.ID); err != nil {
				t.Fatal(err)
			}
		}
	})()
	err = view.MutateWorkspace(ctx, workspace, "document.updated", ref, map[string]string{"title": "Must not persist"}, func(data *domain.Bootstrap) error {
		data.Documents[0].Title = "Must not persist"
		return nil
	})
	if used := ResidentWriteStatsForTesting()["installed-copy.used"] - before; installed && used != 1 {
		t.Errorf("prepared from copy %d times", used)
	}
	if commits != 1 || !errors.Is(err, ErrAuthForbidden) || trace.lockHeld != 0 {
		t.Fatalf("commits=%d lock=%s err=%v stages=%v", commits, trace.lockHeld, err, trace.stages)
	}
	var title string
	if err := f.db.QueryRowContext(ctx, `SELECT `+f.jsonText("data", "title")+` FROM workspace_metadata_records
		WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, ref).Scan(&title); err != nil || title == "Must not persist" {
		t.Fatalf("stored title=%q err=%v", title, err)
	}
}

// A saturated pool can expire the editor's first authorization statement
// while the parent request is still live. No edit has been attempted.
func TestDocumentSaveAuthorizationDeadline(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	config.AuthorizationStatementTimeout = 250 * time.Millisecond
	f := openJournalScaleDatabase(t, config)
	workspace, ref := f.data.Workspace.URLKey, "document_point_00"
	seedDocumentPointDocuments(t, f, time.Now().UTC())
	view := documentPointView(t, f)
	view.metadataResidency.requireCoverage = true
	ctx, cancel := context.WithTimeout(ContextWithActor(t.Context(), f.data.Viewer), 10*time.Second)
	defer cancel()
	ctx, trace := newMutationTrace(ctx, time.Now())
	ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
	ctx = withMutationAggregateID(ctx, ref)
	pool := view.db.queryPool(view.db.withCriticalReads(ctx), "SELECT 1")
	limit := pool.Stats().MaxOpenConnections
	defer pool.SetMaxOpenConns(limit)
	pool.SetMaxOpenConns(1)
	conn, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	before := pool.Stats().WaitCount
	profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}}
	out := &residentWriteOutcome{}
	calls := 0
	handled, err := view.writeResidentDocument(ctx, workspace, "document.updated", nil, profile, func(*domain.Bootstrap) (string, error) {
		calls++
		return ref, ErrInvalidValue
	}, false, out)
	waits := pool.Stats().WaitCount - before
	conn.Close()
	if !handled || calls != 0 || out.written || trace.lockHeld != 0 || waits != 1 || ctx.Err() != nil {
		t.Fatalf("handled=%t calls=%d written=%t held=%s waits=%d request=%v err=%v", handled, calls, out.written, trace.lockHeld, waits, ctx.Err(), err)
	}
	var events int
	if e := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.updated' AND aggregate_id=?", f.data.Workspace.ID, ref).Scan(&events); e != nil || events != 0 {
		t.Fatalf("events=%d err=%v", events, e)
	}
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrDatabaseUnavailable) {
		t.Fatalf("expected a pre-write authorization deadline, got %v", err)
	}
}

func TestDocumentSaveAccessPools(t *testing.T) {
	view, ws := realtimePoolFixture(t)
	edit := residentDocumentEdit{store: view, workspace: ws}
	ctx, db, short := t.Context(), view.db, view.db.critical
	defer db.SetMaxOpenConns(db.Stats().MaxOpenConnections)
	defer short.SetMaxOpenConns(short.Stats().MaxOpenConnections)
	db.SetMaxOpenConns(1)
	short.SetMaxOpenConns(1)
	stamp, epoch, err := view.accessStampAndEpoch(ctx, ws)
	if err != nil || epoch == "" {
		t.Fatal("missing initial authority", err)
	}
	check := func(t *testing.T, ctx context.Context) {
		t.Helper()
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		got, version, err := edit.saveAccessStamp(bounded, nil)
		if err != nil || got != stamp || version != epoch {
			t.Fatalf("stamp=%v epoch=%q err=%v", got, version, err)
		}
	}
	checkGeneration := func(t *testing.T, ctx context.Context) {
		t.Helper()
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		probes := 0
		bounded = WithSQLStatementObserver(bounded, func(q string) {
			if strings.Contains(q, "FROM document_body_generations g") {
				probes++
			}
		})
		got, err := view.DocumentBodyGenerationForRef(bounded, ws, "unjoined-document")
		if err != nil || got.RecordID != "" || probes != 2 {
			t.Fatalf("generation lookups=%d err=%v", probes, err)
		}
	}
	t.Run("main occupied", func(t *testing.T) {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		before := db.Stats().WaitCount
		check(t, ctx)
		if db.Stats().WaitCount != before {
			t.Fatal("editor queued behind business transactions")
		}
	})
	t.Run("short occupied", func(t *testing.T) {
		conn, err := short.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		before := short.Stats().WaitCount
		bounded, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		_, _, err = edit.saveAccessStamp(bounded, nil)
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrDatabaseUnavailable) || short.Stats().WaitCount != before+1 {
			t.Fatal("expected one short wait without main fallback", err)
		}
		// Unproved references must work even when every session connection
		// is occupied and the caller previously selected the short pool.
		checkGeneration(t, db.withCriticalReads(ctx))
		tx, err := db.BeginTx(ctx, metadataReadOptions(db.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		pinned := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: db, workspace: ws, reader: tx})
		check(t, pinned)
		checkGeneration(t, pinned)
	})
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := edit.saveAccessStamp(canceled, nil); !errors.Is(err, context.Canceled) || errors.Is(err, ErrDatabaseUnavailable) {
		t.Fatal("misclassified caller cancellation", err)
	}
	for _, want := range []error{context.Canceled, sql.ErrTxDone} {
		t.Run("workspace confirmation/"+want.Error(), func(t *testing.T) {
			missing := residentDocumentEdit{store: view, workspace: ws + "-missing"}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tx, err := db.BeginTx(t.Context(), metadataReadOptions(db.dialect))
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: db, workspace: missing.workspace, reader: tx})
			reads := 0
			ctx = WithSQLStatementObserver(ctx, func(string) {
				reads++
				if reads == 2 {
					if want == context.Canceled {
						cancel()
					} else if err := tx.Rollback(); err != nil {
						t.Fatal(err)
					}
				}
			})
			_, _, err = missing.saveAccessStamp(ctx, nil)
			if reads != 2 || !errors.Is(err, want) || errors.Is(err, ErrDatabaseUnavailable) {
				t.Fatalf("after %d reads got %v, want %v", reads, err, want)
			}
		})
	}
}

func TestDocumentSaveGenerationProof(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	const plain, collision, other = "document_point_00", "document_point_01", "document_point_02"
	seedDocumentPointDocuments(t, f, time.Now().UTC())
	setAliases := func(aliases ...string) {
		t.Helper()
		if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "document.test.seed", "", nil, func(data *domain.Bootstrap) error {
			for i := range data.Documents {
				if data.Documents[i].ID == other {
					data.Documents[i].PreviousSlugIDs = aliases
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	setAliases(collision, "old-slug")
	_, token, err := f.createSession(ctx, f.data.Viewer)
	if err != nil {
		t.Fatal(err)
	}
	view := documentPointView(t, f)
	view.metadataResidency.requireCoverage = true
	if err := view.RegisterDocumentBodyGeneration(ctx, ws, other, other, []byte("joined")); err != nil {
		t.Fatal(err)
	}
	proof := func(ref string) DocumentSaveCheck {
		_, check, ok := view.DocumentSaveSession(ctx, ws, ref, f.data.Viewer.ID, token)
		if !ok {
			t.Fatal("missing direct session for", ref)
		}
		return check
	}
	check := proof(plain)
	t.Run("unjoined", func(t *testing.T) {
		db := view.db
		if db.dialect != "sqlite" && view.RecordJournalCapture() == RecordJournalCaptureTriggers {
			defer db.SetMaxOpenConns(db.Stats().MaxOpenConnections)
			db.SetMaxOpenConns(1)
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
		}
		before := db.Stats().WaitCount
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		got, err := view.DocumentSaveBodyGeneration(bounded, ws, plain, check)
		if err != nil || got.RecordID != "" || db.Stats().WaitCount != before {
			t.Fatalf("unjoined save queued on main or returned a generation: %v", err)
		}
	})
	// The document resolver prefers an ID, but the separate generation
	// resolver searches only joined documents, including earlier slugs.
	for _, ref := range []string{other, "slug-" + other, "old-slug", collision} {
		var direct DocumentSaveCheck
		if ref == other || ref == collision {
			direct = proof(ref)
		}
		got, err := view.DocumentSaveBodyGeneration(ctx, ws, ref, direct)
		if err != nil || got.RecordID != other || string(got.Seed) != "joined" {
			t.Errorf("reference %q returned %q: %v", ref, got.RecordID, err)
		}
	}
	// The peer's commit leaves the installed index at the old revision.
	// A negative alias result from that index can no longer decide the lookup.
	setAliases(collision, "old-slug", plain)
	got, err := view.DocumentSaveBodyGeneration(ctx, ws, plain, check)
	if err != nil || got.RecordID != other || string(got.Seed) != "joined" {
		t.Fatalf("moved alias returned %q: %v", got.RecordID, err)
	}
}
