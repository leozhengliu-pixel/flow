package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func pointProjectAdd(ctx context.Context, view *SQLiteStore, workspace, id, resource string, prepare func() error) error {
	link := domain.ProjectResource{ID: resource, ProjectID: id, URL: "https://example.test/" + resource, Type: "link"}
	return view.AddProjectResource(ctx, workspace, id, domain.ProjectResourceMutationInput{URL: &link.URL}, func(data *domain.Bootstrap) error {
		if len(data.Projects) != 1 || data.Projects[0].ID != id {
			return sql.ErrNoRows
		}
		p := &data.Projects[0]
		p.Resources = append(p.Resources, link)
		p.UpdatedAt = time.Now().UTC()
		if prepare != nil {
			return prepare()
		}
		return nil
	})
}

func pointProjectRemove(ctx context.Context, view *SQLiteStore, workspace, id, resource string) error {
	return view.RemoveProjectResource(ctx, workspace, id, resource, func(data *domain.Bootstrap) error {
		if len(data.Projects) != 1 || data.Projects[0].ID != id {
			return sql.ErrNoRows
		}
		p := &data.Projects[0]
		n := len(p.Resources)
		p.Resources = slices.DeleteFunc(p.Resources, func(link domain.ProjectResource) bool { return link.ID == resource })
		if len(p.Resources) == n {
			return sql.ErrNoRows
		}
		p.UpdatedAt = time.Now().UTC()
		return nil
	})
}

func requirePointResources(t *testing.T, p domain.Project, ids ...string) {
	t.Helper()
	var got []string
	for _, link := range p.Resources {
		if link.ProjectID != p.ID {
			t.Fatalf("link %q crossed projects: %s vs %s", link.ID, link.ProjectID, p.ID)
		}
		got = append(got, link.ID)
	}
	if !slices.Equal(got, ids) {
		t.Fatalf("%s resources=%v want=%v", p.ID, got, ids)
	}
}

// A peer commits after the callback has read its resources. Only a write
// to the same key should rerun that callback. Neither case needs a reload.
func TestPointProjectResourceInterleavedAppend(t *testing.T) {
	const id = "ci-project-05"
	for _, other := range []string{id, "ci-project-08"} {
		t.Run(other, func(t *testing.T) {
			f, view, workspace := coldIncrementalFixture(t)
			peer := coldIncrementalReloadedView(t, f, workspace)
			var trace WorkspaceReloadTrace
			ctx := WithWorkspaceReloadTrace(ContextWithActor(t.Context(), f.data.Viewer), &trace)
			var callbacks int
			var events []domain.RealtimeEvent
			var hooks []domain.DomainEvent
			view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { events = append(events, event) })
			view.SetWebhookSink(func(_ string, event domain.DomainEvent) { hooks = append(hooks, event) })
			beforeDelta, beforeFull := residentReloadIncrementals.Load(), residentReloadFulls.Load()
			if err := pointProjectAdd(ctx, view, workspace, id, "local", func() error {
				callbacks++
				if callbacks == 1 {
					return pointProjectAdd(ctx, peer, workspace, other, "peer", nil)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			want, ids := 1, []string{"local"}
			if other == id {
				want, ids = 2, []string{"peer", "local"}
			} else {
				requirePointResources(t, documentPointStoredProject(t, f, other), "peer")
			}
			if callbacks != want || len(events) != 1 || len(hooks) != 1 || events[0].Type != "project.resource_created" || hooks[0].Type != events[0].Type {
				t.Fatalf("callbacks=%d want=%d events=%d hooks=%d", callbacks, want, len(events), len(hooks))
			}
			var persisted int
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.resource_created' AND aggregate_id=?", f.data.Workspace.ID, id).Scan(&persisted); err != nil || persisted != want {
				t.Fatalf("persisted=%d want=%d err=%v", persisted, want, err)
			}
			for _, raw := range [][]byte{events[0].Payload, hooks[0].Snapshot} {
				var event struct{ Entity domain.Project }
				if err := json.Unmarshal(raw, &event); err != nil || event.Entity.ID != id || event.Entity.Description != "R&D <notes>" {
					t.Fatalf("event projection: %+v err=%v", event.Entity, err)
				}
				requirePointResources(t, event.Entity, ids...)
			}
			requirePointResources(t, documentPointStoredProject(t, f, id), ids...)
			// The second local write still has a partial installed source.
			if err := pointProjectRemove(ctx, view, workspace, id, "local"); err != nil {
				t.Fatal(err)
			}
			requirePointResources(t, documentPointStoredProject(t, f, id), ids[:len(ids)-1]...)
			if trace.DeltaAttempts != 0 || trace.FullAttempts != 0 || beforeDelta != residentReloadIncrementals.Load() || beforeFull != residentReloadFulls.Load() {
				t.Fatalf("workspace reload: %+v", trace)
			}
		})
	}
}

func TestPointProjectResourcePeerChanges(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	peer := coldIncrementalReloadedView(t, f, workspace)
	const id = "ci-project-05"
	var trace WorkspaceReloadTrace
	ctx := WithWorkspaceReloadTrace(ContextWithActor(t.Context(), f.data.Viewer), &trace)
	if err := pointProjectAdd(ctx, peer, workspace, id, "new", nil); err != nil {
		t.Fatal(err)
	}
	if err := pointProjectRemove(ctx, view, workspace, id, "new"); err != nil {
		t.Fatal(err)
	}
	if err := pointProjectRemove(ctx, peer, workspace, id, "new"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("removed link still present: %v", err)
	}
	if err := pointProjectAdd(ctx, peer, workspace, id, "another", nil); err != nil {
		t.Fatal(err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, id), "another")
	if trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
		t.Fatalf("workspace reload: %+v", trace)
	}
}

func TestPointProjectResourceRecreated(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	const id = "ci-project-05"
	var trace WorkspaceReloadTrace
	ctx := WithWorkspaceReloadTrace(ContextWithActor(t.Context(), f.data.Viewer), &trace)
	var callbacks int
	var events []domain.RealtimeEvent
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events = append(events, e) })
	at := time.Now().UTC().Truncate(time.Second)
	replacement := domain.Project{ID: id, Name: "second lifetime", Description: "new body", Resources: []domain.ProjectResource{{ID: "replacement-link", ProjectID: id}}, ProgressHistory: []domain.ProjectProgressHistoryPoint{{Date: at, Value: 7}}}
	if err := pointProjectAdd(ctx, view, workspace, id, "local", func() error {
		callbacks++
		if callbacks != 1 {
			return nil
		}
		tx := beginFenceTx(t, f.SQLiteStore)
		if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", workspace, id); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		tx = beginFenceTx(t, f.SQLiteStore)
		journalScalePut(t, tx, workspace, "projects", id, replacement)
		return tx.Commit()
	}); err != nil {
		t.Fatal(err)
	}
	if callbacks != 2 || len(events) != 1 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
		t.Fatalf("callbacks=%d events=%d trace=%+v", callbacks, len(events), trace)
	}
	var event struct{ Entity domain.Project }
	if err := json.Unmarshal(events[0].Payload, &event); err != nil || event.Entity.Name != replacement.Name || len(event.Entity.ProgressHistory) != 0 {
		t.Fatalf("unexpected event: %+v err=%v", event.Entity, err)
	}
	requirePointResources(t, event.Entity, "replacement-link", "local")
	project := documentPointStoredProject(t, f, id)
	if project.Name != replacement.Name || project.Description != replacement.Description || len(project.ProgressHistory) != 1 || project.ProgressHistory[0].Value != 7 {
		t.Fatalf("replacement fields lost: %+v", project)
	}
	requirePointResources(t, project, "replacement-link", "local")
}

func TestPointProjectResourceActorSuspended(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	const id = "ci-project-05"
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	var events, callbacks int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events++ })
	err := pointProjectAdd(ctx, view, workspace, id, "denied", func() error {
		callbacks++
		tx := beginFenceTx(t, f.SQLiteStore)
		if _, err := tx.ExecContext(ctx, "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", f.data.Workspace.ID, f.data.Viewer.ID); err != nil {
			return err
		}
		return tx.Commit()
	})
	if !errors.Is(err, ErrAuthForbidden) || callbacks != 1 || events != 0 {
		t.Fatalf("callbacks=%d events=%d err=%v", callbacks, events, err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, id))
}

// An installed generation can change between preparation and publication.
// The outer write must patch the winner, without claiming it has seen all peers.
func TestPointProjectResourceOverlappingLocalInstall(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	const outer, inner = "ci-project-05", "ci-project-08"
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	var trace WorkspaceReloadTrace
	ctx = WithWorkspaceReloadTrace(ctx, &trace)
	var callbacks int
	if err := pointProjectAdd(ctx, view, workspace, outer, "outer", func() error {
		callbacks++
		if callbacks != 1 {
			t.Fatal("unrelated local write repeated the callback")
		}
		return pointProjectAdd(ctx, view, workspace, inner, "inner", nil)
	}); err != nil {
		t.Fatal(err)
	}
	if trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
		t.Fatalf("workspace reload: %+v", trace)
	}
	source, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	if !source.behind.Load() {
		t.Fatal("overlap was certified as current")
	}
	for _, pair := range [][2]string{{outer, "outer"}, {inner, "inner"}} {
		data, err := source.Select(ctx, MetadataRecordScope{Read: []RecordKey{{"projects", pair[0]}}}, metadataWorkBytes())
		if err != nil || len(data.Projects) != 1 {
			t.Fatalf("missing %s: %v", pair[0], err)
		}
		requirePointResources(t, data.Projects[0], pair[1])
	}
}

// A writer can hold the project while its journal capture is about to take
// the version. A resource write waits for the row before it takes anything
// that capture needs, and then finishes in its first attempt.
func TestPointProjectResourceWaitsForCanonicalRow(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("SQLite serializes writers")
	}
	f, view, workspace := coldIncrementalFixture(t)
	const id = "ci-project-05"
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	peer := beginFenceTx(t, f.SQLiteStore)
	var present int
	if err := peer.QueryRowContext(ctx, "SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=? FOR UPDATE", workspace, id).Scan(&present); err != nil {
		t.Fatal(err)
	}
	var attempts, events int
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { events++ })
	done, result := make(chan struct{}), make(chan error, 1)
	go func() {
		defer close(done)
		result <- pointProjectAdd(ctx, view, workspace, id, "after-wait", func() error { attempts++; return nil })
	}()
	if !awaitRowLockWait(t, f.SQLiteStore, done) {
		t.Fatalf("the write did not wait for the canonical row: %v", <-result)
	}
	// The peer's journal capture needs the version next. The waiting write
	// must not hold it.
	if err := peer.QueryRowContext(ctx, "SELECT 1 FROM record_versions WHERE workspace_key=? AND field='projects' AND record_key=? FOR UPDATE NOWAIT", workspace, id).Scan(&present); err != nil {
		t.Fatal(err)
	}
	if err := peer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil || attempts != 1 || events != 1 {
		t.Fatalf("attempts=%d events=%d err=%v", attempts, events, err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, id), "after-wait")
}
