package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"flow/api/internal/domain"
)

// Pause A before its SQL transaction or with its row locked. Document B can
// finish, but a second spelling of the same ID must queue before the callback.
// Use the queue's waiter count as the barrier, never a latency threshold.
func TestDocumentSaveQueue(t *testing.T) {
	for _, mode := range []string{"different", "twice", "in-transaction", "epoch", "same", "slug", "previous", "revoke", "lookup", "policy", "expired-policy", "checkpoint", "content", "projects", "shared-project", "new-reference"} {
		t.Run(mode, func(t *testing.T) {
			config := journalScaleDatabaseConfig(t)
			if mode == "checkpoint" {
				config.DocumentCheckpoints = new(true)
			}
			if mode == "in-transaction" && config.Driver == "sqlite" {
				t.Skip("SQLite permits a single writer")
			}
			f := openJournalScaleDatabase(t, config)
			ws := f.data.Workspace.URLKey
			seedDocumentPointDocuments(t, f, time.Now().UTC())
			const first = "document_point_00"
			const other = "document_point_01"
			linked := mode == "projects" || mode == "shared-project" || mode == "new-reference"
			projectOf := func(id string) string {
				if id == first || mode == "shared-project" {
					return "project_point_00000"
				}
				return "project_point_00001"
			}
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "document.test.alias", "", nil, func(d *domain.Bootstrap) error {
				d.Documents[0].PreviousSlugIDs = []string{"former-first"}
				// The loader may already have synthesized the owner in memory.
				// Give that grant a distinct ID so the fixture actually persists
				// it before we measure the effect of an unrelated title edit.
				doc := &d.Documents[1]
				normalizeDocumentPermissions(doc)
				doc.Permissions[0].ID = "stored-owner-" + other
				if linked {
					d.Projects = append(d.Projects, documentPointProjects(2, 0, d.Documents[0].CreatedAt)...)
					d.Documents[0].ProjectIDs = []string{projectOf(first)}
					d.Documents[1].ProjectIDs = []string{projectOf(other)}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			_, token, err := f.Login(t.Context(), f.data.Viewer.Email, "p09-fixture-password")
			if err != nil {
				t.Fatal(err)
			}
			if mode == "expired-policy" {
				if _, err := f.db.ExecContext(t.Context(), "UPDATE auth_sessions SET expires_at=? WHERE token_hash=?", formatStoredTime(time.Unix(1000, 0)), tokenHash(token)); err != nil {
					t.Fatal(err)
				}
			}
			if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
				t.Fatalf("prepare: %+v %v", report, err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			paused, resume := make(chan struct{}), make(chan struct{})
			var once, policyDenied atomic.Bool
			var policies atomic.Int32
			pause := func() {
				if once.CompareAndSwap(false, true) {
					close(paused)
					select {
					case <-resume:
					case <-ctx.Done():
					}
				}
			}
			if mode == "in-transaction" {
				ctx = context.WithValue(ctx, documentSaveLockedHookKey{}, pause)
			} else {
				defer SetResidentWriteBeforeCommitForTesting(pause)()
			}
			var wg sync.WaitGroup
			defer func() { cancel(); wg.Wait() }()
			type result struct {
				err       error
				written   bool
				callbacks int
			}
			save := func(ctx context.Context, ref, title, session string) <-chan result {
				done := make(chan result, 1)
				wg.Add(1)
				go func() {
					defer wg.Done()
					var closers []func()
					defer func() {
						for _, release := range closers {
							release()
						}
					}()
					ctx = WithMetadataOutputOwner(withMutationAggregateID(ctx, ref), func(fn func()) bool { closers = append(closers, fn); return true })
					if session != "" {
						ctx = ContextWithActor(ctx, f.data.Viewer)
					}
					request := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, EditorSessionToken: session}}
					if (mode == "policy" || mode == "expired-policy") && ref == first {
						request.request.PrepareEditorSave = func(context.Context, domain.Bootstrap) error {
							policies.Add(1)
							if policyDenied.Load() {
								return ErrAuthForbidden
							}
							return nil
						}
					}
					outcome := &residentWriteOutcome{}
					calls := 0
					handled, err := view.writeResidentDocument(ctx, ws, "document.updated", nil, request, func(data *domain.Bootstrap) (string, error) {
						calls++
						if len(data.Documents) != 1 {
							return "", fmt.Errorf("documents=%d", len(data.Documents))
						}
						if ref == first && mode == "lookup" {
							updates, err := data.CollaborationUpdates(ref)
							if err != nil {
								return "", err
							}
							title = fmt.Sprintf("updates=%d", len(updates))
						}
						if ref == first && mode == "content" {
							title = fmt.Sprintf("notices=%d", len(data.Notifications))
						}
						if linked {
							count := 1
							if mode == "new-reference" && ref == first && calls == 2 {
								count = 2
							}
							if len(data.Projects) != count {
								return "", fmt.Errorf("callback %d projects=%d want=%d", calls, len(data.Projects), count)
							}
							for i := range data.Projects {
								project := &data.Projects[i]
								if project.ID != projectOf(ref) {
									continue
								}
								project.Resources = append(project.Resources, domain.ProjectResource{ID: ref, ProjectID: project.ID, Type: "document", Title: title, PinnedTeamIDs: []string{}, CreatedAt: data.Documents[0].CreatedAt})
								if mode == "new-reference" && ref == other {
									project.Resources = append(project.Resources, domain.ProjectResource{ID: first, ProjectID: project.ID, Type: "document", Title: "Back link", PinnedTeamIDs: []string{}, CreatedAt: data.Documents[0].CreatedAt})
								}
							}
						}
						if mode == "epoch" && ref == other {
							data.Documents[0].Restricted = true
						}
						data.Documents[0].Title = title
						return ref, nil
					}, false, outcome)
					if !handled {
						err = errors.New("unexpected scoped writer fallback")
					}
					done <- result{err, outcome.written, calls}
				}()
				return done
			}
			initial := save(ctx, first, "Saved first", token)
			select {
			case <-paused:
			case r := <-initial:
				t.Fatalf("first save did not prepare: %+v", r)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			ref := map[string]string{"same": first, "slug": "slug-" + first, "previous": "former-first"}[mode]
			if ref != "" {
				queued, drop := context.WithCancel(ctx)
				defer drop()
				waiting := save(queued, ref, "Cancelled", "")
				q := &view.db.documentSaves
				for {
					q.mu.Lock()
					blocked := false
					for _, lock := range q.locks {
						blocked = blocked || lock.waiters > 1
					}
					q.mu.Unlock()
					if blocked {
						break
					}
					select {
					case r := <-waiting:
						t.Fatalf("same document bypassed queue: %+v", r)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					default:
						runtime.Gosched()
					}
				}
				// A waiting alias must leave a preparation slot free for B.
				if r := <-save(ctx, other, "Saved second", ""); r.err != nil || !r.written || r.callbacks != 1 {
					t.Fatalf("queued alias consumed another slot: %+v", r)
				}
				drop()
				if r := <-waiting; !errors.Is(r.err, context.Canceled) || r.written || r.callbacks != 0 {
					t.Fatalf("cancelled save: %+v", r)
				}
			}
			if ref == "" {
				var raw []byte
				if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", ws, other).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var stored domain.Document
				if err := json.Unmarshal(raw, &stored); err != nil || len(stored.Permissions) != 1 || stored.Permissions[0].ID != "stored-owner-"+other || stored.Permissions[0].Role != "owner" {
					t.Fatalf("fixture owner grant was not persisted: %v", err)
				}
				before, err := readAuthzEpoch(ctx, f.db, f.data.Workspace.ID)
				if err != nil {
					t.Fatal(err)
				}
				if r := <-save(ctx, other, "Saved second", ""); r.err != nil || !r.written || r.callbacks != 1 {
					t.Fatalf("different document cannot pass a paused preparation: %+v", r)
				}
				if mode == "twice" {
					if r := <-save(ctx, other, "Saved again", ""); r.err != nil || !r.written || r.callbacks != 1 {
						t.Fatalf("second intervening save: %+v", r)
					}
				}
				after, err := readAuthzEpoch(ctx, f.db, f.data.Workspace.ID)
				if err != nil || (after != before) != (mode == "epoch") {
					t.Fatalf("intervening save changed epoch=%t want=%t err=%v", after != before, mode == "epoch", err)
				}
			}
			switch mode {
			case "policy", "expired-policy":
				policyDenied.Store(true)
			case "lookup":
				update := DocumentCollaborationUpdate{ID: "lookup-" + ws, DocumentID: first, Data: []byte{0, 0}, CreatedAt: time.Now().UTC()}
				if ok, err := view.AppendDocumentCollaborationUpdate(ctx, ws, update); err != nil || !ok {
					t.Fatalf("insert lookup: %t, %v", ok, err)
				}
			case "content":
				tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				notice := domain.Notification{ID: "notice-" + ws, SourceID: first, Actor: f.data.Viewer, CreatedAt: time.Now().UTC()}
				if err := writeContentRecord(ctx, tx, ws, "notification", first, notice); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			case "checkpoint":
				read, err := view.BeginDocumentRead(ctx, ws, f.data.Viewer.ID, nil, DocumentReadRequest{Ref: first, AuthorizationOnly: true, SkipProjects: true})
				if err != nil {
					t.Fatal(err)
				}
				head, err := view.StageDocumentCheckpoint(ctx, read, first, "", []byte(`{"patch":"pending"}`), DocumentCollaborationUpdate{DocumentID: first, Data: []byte{0, 0}})
				read.Close()
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := view.ClearDocumentCheckpoint(t.Context(), head); err != nil {
						t.Error(err)
					}
				}()
			case "revoke":
				if err := f.Logout(ctx, token); err != nil {
					t.Fatal(err)
				}
			}
			close(resume)
			r := <-initial
			if mode == "expired-policy" && policies.Load() != 1 {
				t.Fatalf("policy ran again before rejecting expired session: %d", policies.Load())
			}
			deny := map[string]error{"revoke": ErrAuthExpired, "expired-policy": ErrAuthExpired, "policy": ErrAuthForbidden, "checkpoint": ErrDocumentSavePendingCheckpoint}[mode]
			if deny != nil {
				if !errors.Is(r.err, deny) || r.written {
					t.Fatalf("expected %v before writing: %+v", deny, r)
				}
			} else {
				calls := 1
				switch mode {
				case "content", "lookup", "shared-project", "new-reference", "epoch":
					calls = 2
				}
				if r.err != nil || !r.written || r.callbacks != calls {
					t.Fatalf("first save: %+v want %d calls", r, calls)
				}
			}
			installed := scaleColdTeamNative(t, view, ws)
			for _, id := range []string{first, other} {
				want := "Other " + id
				events := 0
				if id == first && deny == nil {
					events = 1
					want = "Saved first"
					if mode == "lookup" {
						want = "updates=1"
					}
					if mode == "content" {
						want = "notices=1"
					}
				}
				if id == other {
					events = 1
					want = "Saved second"
					if mode == "twice" {
						events = 2
						want = "Saved again"
					}
				}
				if linked {
					check := func(projects []domain.Project) {
						t.Helper()
						for _, project := range projects {
							if project.ID != projectOf(id) {
								continue
							}
							for _, resource := range project.Resources {
								if resource.ID == id && resource.Title == want {
									return
								}
							}
						}
						t.Fatalf("missing resource %s with title %q in %s", id, want, projectOf(id))
					}
					check([]domain.Project{documentPointStoredProject(t, f, projectOf(id))})
					check(installed.Projects)
				}
				var count int
				if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.updated' AND aggregate_id=?", f.data.Workspace.ID, id).Scan(&count); err != nil || count != events {
					t.Fatalf("%s events=%d want=%d err=%v", id, count, events, err)
				}
				var raw []byte
				if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", ws, id).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var doc domain.Document
				if err := json.Unmarshal(raw, &doc); err != nil || doc.Title != want {
					t.Fatalf("%s SQL title=%q want=%q err=%v", id, doc.Title, want, err)
				}
				found := false
				for _, d := range installed.Documents {
					if d.ID == id {
						found = d.Title == want
					}
				}
				if !found {
					t.Fatalf("%s missing installed title %q", id, want)
				}
			}
			q := &view.db.documentSaves
			q.mu.Lock()
			remaining := len(q.locks) + len(q.windows)
			q.mu.Unlock()
			if remaining != 0 {
				t.Fatalf("retained %d save locks", remaining)
			}
		})
	}
}

// A missing link, a different generation with the same stamp, a write to
// our own ordinal, or an overwritten slot invalidates the entire proof.
func TestDocumentSaveAdvanceChain(t *testing.T) {
	window := &documentSaveWindow{}
	sources := make([]metadataLogicalSource, len(window.history)+2)
	for i := range sources {
		sources[i].stamp = copyStamp{workspaceID: "workspace", revision: int64(i)}
	}
	edit := &residentDocumentEdit{
		admission: &documentSaveAdmission{window: window},
		stored:    &sources[0], base: &documentPointBase{best: 3},
	}
	check := func(label string, to *metadataLogicalSource, want bool) {
		t.Helper()
		if _, ok := edit.advanceProjects(to); ok != want {
			t.Fatalf("%s: accepted=%t want=%t", label, ok, want)
		}
	}
	for i := range window.history {
		window.step(int64(i)).Store(&documentSaveAdvance{
			from: weak.Make(&sources[i]), to: weak.Make(&sources[i+1]), document: 7, project: -1,
		})
	}
	last := &sources[len(window.history)]
	check("full chain", last, true)
	check("unrelated reload", &metadataLogicalSource{stamp: last.stamp}, false)
	last.behind.Store(true)
	check("behind", last, false)
	last.behind.Store(false)
	link := window.step(1)
	original := link.Swap(nil)
	check("gap", last, false)
	other := *original
	other.document = edit.base.best
	link.Store(&other)
	check("touches target", last, false)
	other = *original
	other.from = weak.Make(&metadataLogicalSource{stamp: sources[1].stamp})
	link.Store(&other)
	check("broken identity", last, false)
	link.Store(original)
	check("over capacity", &sources[len(window.history)+1], false)
}

func TestDocumentSaveQueueAdmission(t *testing.T) {
	var q documentSaveQueues
	enter := func(workspace, id string) func() {
		t.Helper()
		a, err := q.acquire(t.Context(), workspace, id, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return a.release
	}
	busy := func(id string) {
		t.Helper()
		if a, err := q.acquire(t.Context(), "ws", id, time.Millisecond); err == nil {
			a.release()
			t.Fatalf("unexpected admission for %q", id)
		} else if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	}
	first := enter("ws", "one")
	busy("one")
	busy("")
	second := enter("ws", "two")
	busy("three")
	enter("other", "one")()
	first()
	second()
	exclusive := enter("ws", "")
	busy("one")
	exclusive()
	if len(q.locks) != 0 || len(q.windows) != 0 {
		t.Fatal("cancelled acquisitions left queue entries")
	}
}
