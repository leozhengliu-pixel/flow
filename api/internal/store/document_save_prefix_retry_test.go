package store

import (
	"errors"
	"strconv"
	"testing"

	"flow/api/internal/domain"
)

// A writer serving a different request can advance the private build
// prefix while this save is already admitted and waiting for a refresh.
func TestDocumentSavePrefixRetry(t *testing.T) {
	for _, mode := range []string{"save", "epoch", "pruned"} {
		t.Run(mode, func(t *testing.T) {
			f, peer, _, ws := completeProjectInsertFixture(t)
			ctx, id := t.Context(), f.data.Workspace.ID
			_, token, err := f.createSession(ctx, f.data.Viewer)
			if err != nil {
				t.Fatal(err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			edit := summaryEditContext(ctx, f.data.Viewer)
			for i := range documentProjectJournalLimit + 1 {
				if err := editSummary(edit, peer, ws, "peer "+strconv.Itoa(i), nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := editSummary(edit, view, ws, "first local", nil); err != nil {
				t.Fatal(err)
			}
			const ref = "ci-doc-0"
			admission, err := view.db.documentSaves.acquire(ctx, ws, ref, documentSaveQueueLimit)
			if err != nil {
				t.Fatal(err)
			}
			defer admission.release()
			write := withMutationAggregateID(ContextWithActor(ctx, f.data.Viewer), ref)
			write = WithMetadataOutputOwner(write, func(close func()) bool { t.Cleanup(close); return true })
			profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, EditorSessionToken: token}}
			calls, statements := 0, 0
			attempt := func(want bool) {
				t.Helper()
				statements = 0
				out := &residentWriteOutcome{}
				read := WithSQLStatementObserver(write, func(string) { statements++ })
				handled, reason, err := view.writeResidentDocumentOnce(read, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
					calls++
					if !want || len(data.Documents) != 1 || data.Documents[0].ID != ref {
						t.Fatal("callback without a verified input")
					}
					data.Documents[0].Title = "after new prefix"
					return ref, nil
				}, false, out, admission)
				if err != nil || handled != want || out.written != want || !want && reason != "generation stamp unknown" {
					t.Fatalf("handled=%t written=%t want=%t reason=%q err=%v", handled, out.written, want, reason, err)
				}
			}
			attempt(false)
			if statements == 0 || admission.summary.done || admission.summary.minRevision <= admission.summary.before.revision {
				t.Fatal("did not record an oversized revision interval")
			}
			attempt(false)
			if statements != 0 {
				t.Fatal("unchanged prefix retried")
			}
			hook := func() {
				residentReloadBeforeInstall.Store(nil)
				if err := editSummary(edit, view, ws, "winner", nil); err != nil {
					t.Fatal(err)
				}
			}
			prior := residentReloadBeforeInstall.Swap(&hook)
			defer residentReloadBeforeInstall.Store(prior)
			if err := view.tryReloadKnownPublication(WithPeerInstall(ctx), ws, true); !errors.Is(err, errResidentReloadRace) {
				t.Fatal("expected raced installation", err)
			}
			residentReloadBeforeInstall.Store(prior)
			switch mode {
			case "epoch":
				_, err = f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", id)
			case "pruned":
				_, err = f.db.ExecContext(ctx, "UPDATE workspace_record_journal_heads SET pruned=head WHERE workspace_id=?", id)
			}
			if err != nil {
				t.Fatal(err)
			}
			attempt(mode == "save")
			if statements == 0 || !admission.summary.done {
				t.Fatal("never consumed the newer prefix")
			}
			if mode != "save" {
				attempt(false)
				if statements != 0 || calls != 0 {
					t.Fatal("retried an unprovable interval")
				}
				return
			}
			var events int
			err = f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.updated' AND aggregate_id=?", id, ref).Scan(&events)
			if err != nil || events != 1 || calls != 1 || documentSaveInstalledProject(t, view, ws, summaryProjectID).Summary != "winner" {
				t.Fatalf("events=%d callbacks=%d err=%v", events, calls, err)
			}
		})
	}
}

func TestDocumentSaveResidentPolicy(t *testing.T) {
	var empty domain.Bootstrap
	if !sameDocumentResidentPolicy(empty, empty) {
		t.Fatal("identical policies rejected")
	}
	variants := map[string]domain.Bootstrap{
		"Workspace":         {Workspace: domain.Workspace{Name: "changed"}},
		"Viewer":            {Viewer: domain.User{App: true}},
		"ViewerRole":        {ViewerRole: "changed"},
		"WorkspaceSettings": {WorkspaceSettings: domain.WorkspaceSettings{FiscalMonth: "May"}},
		"Teams":             {Teams: []domain.Team{}},
		"TeamSettings":      {TeamSettings: map[string]domain.TeamSettings{}},
		"TeamParents":       {TeamParents: map[string]string{}},
		"TeamByID":          {TeamByID: map[string]int{}},
		"TeamByKey":         {TeamByKey: map[string]string{}},
		"TeamChildren":      {TeamChildren: map[string][]string{}},
	}
	for field := range residentFields() {
		changed, ok := variants[field]
		if !ok || sameDocumentResidentPolicy(empty, changed) {
			t.Errorf("unchecked resident field %s", field)
		}
	}
}

func TestDocumentSavePrefixWindow(t *testing.T) {
	for _, bound := range []string{"revision", "journal"} {
		t.Run(bound, func(t *testing.T) {
			p := documentSummaryProbe{generation: "g", before: copyStamp{workspaceID: "w", revision: 10}}
			if bound == "revision" {
				p.minRevision = 16
			} else {
				p.minHead = 26
			}
			base := &coldPublishState{generation: "g", stamp: copyStamp{workspaceID: "w", revision: 15}, journal: &recordFenceJournal{head: 25}}
			for _, mode := range []string{"workspace", "generation", "missing"} {
				other, probe := *base, p
				switch mode {
				case "workspace":
					other.stamp.workspaceID = "other"
				case "generation":
					other.generation = "other"
				case "missing":
					other.journal = nil
				}
				if probe.begin(&other) || !probe.done {
					t.Fatalf("probe survived change of %s", mode)
				}
			}
			if p.begin(base) || p.done {
				t.Fatal("spent the retry before the interval could fit")
			}
			base.stamp.revision++
			base.journal.head++
			if !p.begin(base) || !p.done {
				t.Fatal("lost the retry at the inclusive boundary")
			}
			base.stamp.revision++
			if p.begin(base) {
				t.Fatal("third probe admitted")
			}
		})
	}
}
