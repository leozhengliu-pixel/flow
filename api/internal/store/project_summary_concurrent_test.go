package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Each replica edits both projects, with a different registered member per
// edit. All four callbacks see the same initial rows. They can meet here
// because preparation releases its SQL connection before the callback.
// One SQLite connection excludes engine busy errors while the two replicas
// still have independent write queues and installed generations.
func TestProjectScopedSummaryConcurrentPublication(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("single-connection SQLite schedule")
	}
	f, _, ws := coldIncrementalFixture(t)
	projects := documentPointProjects(2, 3, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.summary_seed", "", nil, func(data *domain.Bootstrap) error {
		for i := range projects {
			projects[i].TeamIDs = []string{data.Teams[0].ID}
			projects[i].Status = data.ProjectStatuses[0]
			projects[i].UpdatedAt = projects[i].CreatedAt
		}
		data.Projects = projects
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var actors [4]domain.User
	var tokens [4]string
	for i := range actors {
		actors[i], tokens[i] = rotationMember(t, f, true)
	}
	views := [2]*SQLiteStore{coldIncrementalReloadedView(t, f, ws), coldIncrementalReloadedView(t, f, ws)}
	f.db.SetMaxOpenConns(1)
	for round := range 3 {
		runConcurrentSummaryRound(t, f, views, actors, tokens, projects, round)
	}
}

func runConcurrentSummaryRound(t *testing.T, f scaleFixture, views [2]*SQLiteStore, actors [4]domain.User, tokens [4]string, projects []domain.Project, round int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ws, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	var mu sync.Mutex
	var published []domain.RealtimeEvent
	for _, view := range views {
		view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
			if e.Type == "project.updated" {
				mu.Lock()
				published = append(published, e)
				mu.Unlock()
			}
		})
	}

	var edits [4]struct {
		actor, id, value string
		preimages        []string
		err              error
	}
	var arrived atomic.Int32
	release := make(chan struct{})
	var writers sync.WaitGroup
	for i := range edits {
		view := views[i/2]
		actor := (i + round) % len(actors)
		edit := &edits[i]
		edit.actor = actors[actor].ID
		edit.id = projects[i%2].ID
		edit.value = fmt.Sprintf("round %d edit %d", round, i)
		writers.Go(func() {
			write := WithProjectResourceSession(summaryEditContext(ctx, actors[actor]), tokens[actor], allowProjectFixtureMethod)
			scope := MetadataRecordScope{Write: []RecordKey{{"projects", edit.id}}}
			handled, err := view.TryProjectSummary(write, ws, workspaceID, edit.id, domain.ProjectMutationInput{Summary: &edit.value}, scope, func(b *domain.Bootstrap) error {
				if len(b.Projects) != 1 || b.Projects[0].ID != edit.id || b.Viewer.ID != edit.actor {
					return errors.New("wrong scoped project or editor")
				}
				p := &b.Projects[0]
				edit.preimages = append(edit.preimages, p.Summary)
				if len(edit.preimages) == 1 {
					if arrived.Add(1) == int32(len(edits)) {
						close(release)
					}
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				p.Summary = edit.value
				p.UpdatedAt = time.Now().UTC()
				return nil
			})
			if err == nil && !handled {
				err = errors.New("summary writer declined the edit")
			}
			edit.err = err
			if err != nil {
				cancel()
			}
		})
	}
	writers.Wait()

	for i, edit := range edits {
		// Each other editor can invalidate this attempt only once. A
		// same-project retry is required, exhausting the attempts is not.
		switch {
		case errors.Is(edit.err, io.ErrUnexpectedEOF), errors.Is(edit.err, io.EOF):
			t.Errorf("round %d edit %d truncated input after %d callbacks: %v", round, i, len(edit.preimages), edit.err)
		case errors.Is(edit.err, ErrConcurrentWrite):
			t.Errorf("round %d edit %d exhausted conflict retries: %v", round, i, edit.err)
		case edit.err != nil:
			t.Errorf("round %d edit %d: %v", round, i, edit.err)
		case len(edit.preimages) == 0 || len(edit.preimages) > fullMutationAttempts || edit.preimages[0] != projects[i%2].Summary:
			t.Errorf("round %d edit %d wrong initial row or retry count: %q", round, i, edit.preimages)
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	for i, project := range projects {
		got := documentPointStoredProject(t, f, project.ID)
		first, last := edits[i], edits[i+2]
		if got.Summary == first.value {
			first, last = last, first
		}
		if got.Summary != last.value || first.preimages[len(first.preimages)-1] != project.Summary || last.preimages[len(last.preimages)-1] != first.value {
			t.Fatalf("round %d project %s: summary %q, callback inputs %q and %q", round, project.ID, got.Summary, first.preimages, last.preimages)
		}
		if !reflect.DeepEqual(got.ProgressHistory, project.ProgressHistory) || got.Description != project.Description {
			t.Fatalf("round %d project %s lost unrelated fields", round, project.ID)
		}
		projects[i].Summary = got.Summary
	}

	if len(published) != len(edits) {
		t.Fatalf("round %d published %d events", round, len(published))
	}
	for _, edit := range edits {
		var id string
		if err := f.db.QueryRowContext(ctx, "SELECT id FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=? AND actor_id=? ORDER BY seq DESC LIMIT 1", workspaceID, edit.id, edit.actor).Scan(&id); err != nil {
			t.Fatal(err)
		}
		matches := 0
		for _, e := range published {
			if e.ID == id && e.AggregateID == edit.id && e.ActorID == edit.actor {
				var body struct{ Entity domain.Project }
				if err := json.Unmarshal(e.Payload, &body); err != nil || body.Entity.ID != edit.id || body.Entity.Summary != edit.value {
					t.Fatalf("round %d wrong event postimage for %s: %v", round, edit.value, err)
				}
				matches++
			}
		}
		if matches != 1 {
			t.Fatalf("round %d %s: %d matching publications", round, edit.value, matches)
		}
	}
	var total int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.updated'", workspaceID).Scan(&total); err != nil || total != (round+1)*len(edits) {
		t.Fatalf("round %d persisted events=%d err=%v", round, total, err)
	}
}
