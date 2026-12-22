package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestDocumentSaveAcrossProjectSummary(t *testing.T) {
	for _, mode := range []string{"solo", "project", "local", "three", "reverse", "logout", "policy", "allowed", "expired-policy", "orphan-status"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			const ref = "ci-doc-0"
			const title = "independent save"
			const edit = "unrelated project"
			_, token, err := f.createSession(ctx, f.data.Viewer)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "expired-policy" {
				if _, err := f.db.ExecContext(ctx, "UPDATE auth_sessions SET expires_at=? WHERE token_hash=?", formatStoredTime(time.Unix(1000, 0)), tokenHash(token)); err != nil {
					t.Fatal(err)
				}
			}
			// A missing directory status preserves the project's embedded
			// status on recovery. Equal IDs do not imply equal displays.
			orphan := func(name string) {
				t.Helper()
				project := documentPointStoredProject(t, f, summaryProjectID)
				project.Status = domain.ProjectStatus{ID: "no-directory-entry", Name: name}
				tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				journalScalePut(t, tx, ws, "projects", project.ID, project)
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "orphan-status" {
				orphan("before")
			}
			view := coldIncrementalReloadedView(t, f, ws)
			peer := coldIncrementalReloadedView(t, f, ws)
			type snap struct{ doc, root, epoch, project int64 }
			read := func() (s snap) {
				t.Helper()
				for key, dst := range map[RecordKey]*int64{
					{"documents", ref}: &s.doc, {"@core", "root"}: &s.root, {"projects", summaryProjectID}: &s.project,
				} {
					if err := f.db.QueryRowContext(ctx, "SELECT version FROM record_versions WHERE workspace_key=? AND field=? AND record_key=? AND deleted=0", ws, key.Kind, key.ID).Scan(dst); err != nil {
						t.Fatal(err)
					}
				}
				if err := f.db.QueryRowContext(ctx, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?", f.data.Workspace.ID).Scan(&s.epoch); err != nil {
					t.Fatal(err)
				}
				return
			}
			before := read()
			n := map[string]int{"project": 1, "local": 1, "three": 3, "policy": 1, "allowed": 1, "expired-policy": 1}[mode]
			if mode == "local" {
				peer = view
			}
			expected := before
			finalEdit := ""
			calls, checks := 0, 0
			defer SetResidentWriteBeforeCommitForTesting(func() {
				checks++
				if checks != 1 {
					return
				}
				switch mode {
				case "project", "local", "three", "policy", "allowed", "expired-policy":
					for range n {
						finalEdit += edit
						if err := editSummary(summaryEditContext(ctx, f.data.Viewer), peer, ws, finalEdit, nil); err != nil {
							t.Fatal(err)
						}
						expected.project++
						want := expected
						if got := read(); got != want {
							t.Fatalf("unexpected dependency got=%+v want=%+v", got, want)
						}
					}
				case "orphan-status":
					orphan("after")
				case "reverse":
					if err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), peer, ws, summaryProjectID, ref, nil); err != nil {
						t.Fatal(err)
					}
				case "logout":
					if err := f.Logout(ctx, token); err != nil {
						t.Fatal(err)
					}
				}
			})()
			var reload WorkspaceReloadTrace
			write, trace := newMutationTrace(WithWorkspaceReloadTrace(ContextWithActor(ctx, f.data.Viewer), &reload), time.Now())
			write = WithMetadataOutputOwner(withMutationAggregateID(write, ref), func(close func()) bool { t.Cleanup(close); return true })
			profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, EditorSessionToken: token}}
			policies := 0
			if mode == "policy" || mode == "allowed" || mode == "expired-policy" {
				profile.request.PrepareEditorSave = func(context.Context, domain.Bootstrap) error {
					policies++
					if policies > 1 && mode != "allowed" {
						return ErrAuthForbidden
					}
					return nil
				}
			}
			outcome := &residentWriteOutcome{}
			handled, err := view.writeResidentDocument(write, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
				calls++
				if mode == "reverse" && calls > 1 {
					if len(data.Projects) != 1 || data.Projects[0].ID != summaryProjectID {
						t.Fatal("retry missed new reverse dependency")
					}
					return "", ErrNoMutation
				}
				if len(data.Documents) != 1 || data.Documents[0].ID != ref || len(data.Documents[0].ProjectIDs) != 0 || len(data.Projects) != 0 {
					t.Fatal("expected a standalone document")
				}
				data.Documents[0].Title = title
				return ref, nil
			}, false, outcome)
			var events int
			if e := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.updated' AND aggregate_id=?", f.data.Workspace.ID, ref).Scan(&events); e != nil {
				t.Fatal(e)
			}
			var raw []byte
			if e := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", ws, ref).Scan(&raw); e != nil {
				t.Fatal(e)
			}
			var doc domain.Document
			if e := json.Unmarshal(raw, &doc); e != nil {
				t.Fatal(e)
			}
			after := read()
			t.Logf("mode=%s handled=%t err=%v calls=%d checks=%d written=%t events=%d fallback=%s reload=%+v", mode, handled, err, calls, checks, outcome.written, events, trace.fallbackReason, reload)
			if !handled || trace.lockHeld != 0 || checks == 0 {
				t.Fatal("expected point writer with no workspace mutex")
			}
			if mode == "reverse" {
				if !errors.Is(err, ErrNoMutation) || calls != 2 || outcome.written || events != 0 || doc.Title == title || after.doc != before.doc {
					t.Fatal("stale save crossed a new reverse dependency")
				}
				return
			}
			if mode == "policy" {
				if !errors.Is(err, ErrAuthForbidden) || policies != 2 || outcome.written || events != 0 || doc.Title == title || after.doc != before.doc {
					t.Fatalf("lost policy change: policies=%d err=%v", policies, err)
				}
				return
			}
			if mode == "allowed" && policies != 2 || mode == "expired-policy" && policies != 1 {
				t.Fatalf("wrong policy order: %d", policies)
			}
			if mode == "logout" || mode == "expired-policy" {
				if !errors.Is(err, ErrAuthExpired) || outcome.written || events != 0 || doc.Title == title || after.doc != before.doc {
					t.Fatal("revoked session edited document or unexpected refusal")
				}
				return
			}
			if n > 0 && (after.project != before.project+int64(n) || documentPointStoredProject(t, f, summaryProjectID).Summary != finalEdit) {
				t.Fatal("missing project edit")
			}
			if err != nil || !outcome.written || doc.Title != title || events != 1 || after.doc != before.doc+1 {
				t.Fatalf("unexpected save outcome before=%+v after=%+v", before, after)
			}
			source, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Release()
			stamp, err := readMetadataStamp(ctx, f.db, ws)
			if err != nil || source.behind.Load() || source.Stamp() != stamp {
				t.Fatalf("publication not current: %v", err)
			}
			installed := scaleColdTeamNative(t, view, ws)
			seen := false
			for _, project := range installed.Projects {
				if project.ID == summaryProjectID {
					seen = true
					if mode == "orphan-status" && project.Status.Name != "after" {
						t.Fatal("published stale embedded status")
					}
					if n > 0 && project.Summary != finalEdit {
						t.Fatal("publication lost peer summary")
					}
				}
			}
			if !seen {
				t.Fatal("project missing in publication")
			}
			if mode == "orphan-status" {
				if calls != 2 || checks != 2 {
					t.Fatal("did not reject unverifiable status change")
				}
				return
			}
			var retries, refreshes int
			for _, stage := range trace.stages {
				switch stage.name {
				case "retry":
					retries++
				case "snapshot_refresh":
					refreshes++
				}
			}
			t.Logf("mode=%s retries=%d refreshes=%d project_commits=%d", mode, retries, refreshes, after.project-before.project)
			if calls != 1 || checks != 1 || reload.DeltaAttempts != 0 || reload.FullAttempts != 0 {
				t.Errorf("unrelated edit invalidated preparation")
			}
		})
	}
}

// A committed editor save cannot retry if the extra certification read
// fails. A peer committing before installation makes this deterministic,
// independent of the revision shard chosen by either transaction.
func TestDocumentSaveCommittedStamp(t *testing.T) {
	for _, mode := range []string{"solo", "peer", "cancel", "newer"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			const ref = "ci-doc-0"
			const title = "saved exactly once"
			const summary = "peer committed before install"
			view := coldIncrementalReloadedView(t, f, ws)
			peer := coldIncrementalReloadedView(t, f, ws)
			write, cancel := context.WithCancel(context.WithValue(ctx, pausedCommitKey{}, true))
			defer cancel()
			write = WithMetadataOutputOwner(withMutationAggregateID(ContextWithActor(write, f.data.Viewer), ref), func(close func()) bool { t.Cleanup(close); return true })
			profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}}
			calls, commits := 0, 0
			var winner *metadataLogicalSource
			var final copyStamp
			f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
				capture := tx.metadataCommitStamps[ws]
				if capture == nil || tx.context().Value(pausedCommitKey{}) == nil {
					return
				}
				commits++
				if capture.recordFenced || capture.base == nil || capture.value.revision != capture.base.revision+capture.ownAdvance {
					t.Fatal("weakened editor commit guard")
				}
				final = capture.value
				switch mode {
				case "peer", "newer":
					if err := editSummary(summaryEditContext(ctx, f.data.Viewer), peer, ws, summary, nil); err != nil {
						t.Fatal(err)
					}
					if mode == "newer" {
						if err := view.ReloadWorkspace(ctx, ws); err != nil {
							t.Fatal(err)
						}
						var err error
						winner, err = view.retainMetadataLogicalSource(ctx, ws)
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(winner.Release)
					}
				case "cancel":
					cancel()
				}
			}})
			defer f.db.commitHooks.Store(nil)
			outcome := &residentWriteOutcome{}
			handled, err := view.writeResidentDocument(write, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
				calls++
				data.Documents[0].Title = title
				return ref, nil
			}, false, outcome)
			if !handled || err != nil || !outcome.written || calls != 1 || commits != 1 {
				t.Fatalf("handled=%v err=%v written=%v calls=%d commits=%d", handled, err, outcome.written, calls, commits)
			}
			var events int
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.updated' AND aggregate_id=?", f.data.Workspace.ID, ref).Scan(&events); err != nil || events != 1 {
				t.Fatalf("document events=%d err=%v", events, err)
			}
			source, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Release()
			stamp, err := readMetadataStamp(ctx, f.db, ws)
			if err != nil {
				t.Fatal(err)
			}
			if winner != nil && winner != source {
				t.Fatal("late editor install replaced a newer generation")
			}
			uncertain := view.dialect != "sqlite" && (mode == "peer" || mode == "cancel")
			if uncertain {
				if !source.behind.Load() || source.Stamp().revision >= 0 || source.committedStamp() != final {
					t.Fatalf("uncertified generation: behind=%v stamp=%v committed=%v", source.behind.Load(), source.Stamp(), source.committedStamp())
				}
			} else if source.behind.Load() || source.Stamp().revision < 0 || mode != "peer" && source.Stamp() != stamp {
				t.Fatal("lost an exact generation")
			}
			state, err := view.WorkspacePeerState(ctx, ws)
			if err != nil || state.Current != (mode != "peer" && !uncertain) {
				t.Fatalf("state=%+v err=%v", state, err)
			}
			if err := view.RefreshInstalledMetadataSource(ctx, ws); err != nil {
				t.Fatal(err)
			}
			if !view.residentPeerSourceCurrent(ws, stamp) {
				t.Fatal("failed to recover to committed SQL")
			}
			installed := scaleColdTeamNative(t, view, ws)
			var saved, updated bool
			for _, d := range installed.Documents {
				if d.ID == ref {
					saved = d.Title == title
				}
			}
			for _, p := range installed.Projects {
				if p.ID == summaryProjectID {
					updated = p.Summary == summary
				}
			}
			if !saved || updated != (mode == "peer" || mode == "newer") {
				t.Fatalf("saved=%v peer=%v", saved, updated)
			}
		})
	}
}
