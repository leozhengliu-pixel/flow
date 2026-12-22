package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestDocumentSaveSummarySource(t *testing.T) {
	for _, mode := range []string{"save", "expired", "already-expired", "reverse", "missing", "epoch", "pending", "pruned", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			f, writer, _, ws := completeProjectInsertFixture(t)
			ctx := t.Context()
			_, token, err := f.createSession(ctx, f.data.Viewer)
			if err != nil {
				t.Fatal(err)
			}
			expire := func() {
				t.Helper()
				if _, err := f.db.ExecContext(ctx, "UPDATE auth_sessions SET expires_at=? WHERE token_hash=?", formatStoredTime(time.Unix(1000, 0)), tokenHash(token)); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "already-expired" {
				expire()
			}
			view := coldIncrementalReloadedView(t, f, ws)
			const ref = "ci-doc-0"
			const summary = "latest compact summary"
			edit := summaryEditContext(ctx, f.data.Viewer)
			if err := editSummary(edit, writer, ws, "peer", nil); err != nil {
				t.Fatal(err)
			}
			if err := editSummary(edit, view, ws, summary, nil); err != nil {
				t.Fatal(err)
			}
			installed, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer installed.Release()
			if installed.Stamp().revision >= 0 || !installed.behind.Load() {
				t.Fatal("expected a partial local installation")
			}
			before := view.MetadataWorkUsedForTesting()
			check := func(want bool) {
				t.Helper()
				snapshot := view.documentSummarySource(ctx, ws, f.data.Workspace.ID)
				if snapshot != nil {
					stamp, err := readMetadataStamp(ctx, f.db, ws)
					if err != nil || snapshot == installed || snapshot.Stamp() != stamp || snapshot.fenceState.Load() != nil {
						t.Fatalf("invalid private snapshot: %v", err)
					}
					snapshot.Release()
				}
				if (snapshot != nil) != want || view.MetadataWorkUsedForTesting() != before {
					t.Fatalf("snapshot=%t want=%t work before=%d after=%d", snapshot != nil, want, before, view.MetadataWorkUsedForTesting())
				}
				current, err := view.retainMetadataLogicalSource(ctx, ws)
				if err != nil {
					t.Fatal(err)
				}
				current.Release()
				if current != installed {
					t.Fatal("private snapshot replaced installed source")
				}
			}
			check(true)
			wantDelta := 0
			switch mode {
			case "pending", "pruned":
				id := f.data.Workspace.ID
				if mode == "pruned" {
					_, err = f.db.ExecContext(ctx, "UPDATE workspace_record_journal_heads SET pruned=head WHERE workspace_id=?", id)
				} else {
					_, err = f.db.ExecContext(ctx, "UPDATE record_journal SET seq=NULL WHERE workspace_id=? AND seq=(SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?)", id, id)
				}
				if err != nil {
					t.Fatal(err)
				}
				check(false)
				return
			case "cancel":
				probe, cancel := context.WithCancel(ctx)
				defer cancel()
				seenJournal, seenProject := false, false
				probe = WithSQLStatementObserver(probe, func(query string) {
					if strings.Contains(query, "SELECT j.id,j.seq,j.authz_epoch") {
						seenJournal = view.MetadataWorkUsedForTesting()-before >= 2<<20
					}
					if strings.Contains(query, "SELECT m.generation,b.version,e.epoch") {
						seenProject = view.MetadataWorkUsedForTesting()-before < 2<<20
						cancel()
					}
				})
				if input := view.documentSummarySource(probe, ws, f.data.Workspace.ID); input != nil {
					input.Release()
					t.Fatal("cancelled snapshot returned a source")
				}
				if !seenJournal || !seenProject || probe.Err() == nil || view.MetadataWorkUsedForTesting() != before {
					t.Fatalf("journal lease=%t released before row=%t cancelled=%v work before=%d after=%d", seenJournal, seenProject, probe.Err(), before, view.MetadataWorkUsedForTesting())
				}
				check(true)
				return
			case "reverse":
				if err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), writer, ws, summaryProjectID, ref, nil); err != nil {
					t.Fatal(err)
				}
				check(false)
				return
			case "missing":
				forgetColdPublications(view.metadataResidency, ws)
				check(false)
				return
			case "epoch":
				if _, err := f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", f.data.Workspace.ID); err != nil {
					t.Fatal(err)
				}
				check(false)
				return
			case "expired":
				// Expiry changed after the snapshot and advanced the authorization
				// epoch. The refreshed writer still has to reject the session.
				expire()
				check(false)
				wantDelta = 1
			}

			documentVersion := func() int64 {
				t.Helper()
				var version int64
				if err := f.db.QueryRowContext(ctx, "SELECT version FROM record_versions WHERE workspace_key=? AND field='documents' AND record_key=? AND deleted=0", ws, ref).Scan(&version); err != nil {
					t.Fatal(err)
				}
				return version
			}
			prior := documentVersion()
			var trace WorkspaceReloadTrace
			write := WithWorkspaceReloadTrace(withMutationAggregateID(ContextWithActor(ctx, f.data.Viewer), ref), &trace)
			write = WithMetadataOutputOwner(write, func(close func()) bool { t.Cleanup(close); return true })
			profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, EditorSessionToken: token}}
			out := &residentWriteOutcome{}
			calls := 0
			handled, err := view.writeResidentDocument(write, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
				calls++
				if len(data.Documents) != 1 || data.Documents[0].ID != ref || len(data.Projects) != 0 {
					t.Fatal("wrong editor inputs")
				}
				data.Documents[0].Title = "private save"
				return ref, nil
			}, false, out)
			var events int
			if e := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.updated' AND aggregate_id=?", f.data.Workspace.ID, ref).Scan(&events); e != nil {
				t.Fatal(e)
			}
			if !handled || calls != 1 || trace.FullAttempts != 0 || trace.DeltaAttempts != wantDelta {
				t.Fatalf("handled=%t calls=%d trace=%+v err=%v", handled, calls, trace, err)
			}
			if mode == "expired" || mode == "already-expired" {
				if !errors.Is(err, ErrAuthExpired) || out.written || events != 0 || documentVersion() != prior {
					t.Fatalf("expired session: written=%t events=%d err=%v", out.written, events, err)
				}
				return
			}
			if err != nil || !out.written || events != 1 || documentVersion() != prior+1 {
				t.Fatalf("written=%t events=%d err=%v", out.written, events, err)
			}
			got := documentSaveInstalledProject(t, view, ws, summaryProjectID)
			fresh := coldIncrementalReloadedView(t, f, ws)
			if got.Summary != summary || !reflect.DeepEqual(got, documentSaveInstalledProject(t, fresh, ws, summaryProjectID)) {
				t.Fatal("installed compact project differs from SQL")
			}
		})
	}
}
