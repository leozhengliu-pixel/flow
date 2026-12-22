package store

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Rotate registered editors and vary the size and ordinal of each replaced
// row. Keep both replicas live through a sequence of partial publications.
func TestProjectScopedSummaryRepeatedPublication(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	team := f.data.Teams[0].ID
	projects := documentPointProjects(78, 3, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.summary_seed", "", nil, func(data *domain.Bootstrap) error {
		for i := range projects {
			projects[i].TeamIDs = []string{team}
			projects[i].Status = data.ProjectStatuses[0]
			projects[i].UpdatedAt = projects[i].CreatedAt
		}
		data.Projects = projects
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var actors [5]domain.User
	var tokens [5]string
	for i := range actors {
		actors[i], tokens[i] = rotationMember(t, f, true)
	}
	views := []*SQLiteStore{coldIncrementalReloadedView(t, f, ws), coldIncrementalReloadedView(t, f, ws)}
	var events int
	for _, v := range views {
		v.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
			if e.Type == "project.updated" {
				events++
			}
		})
	}
	var trace WorkspaceReloadTrace
	for i := range 96 {
		actor := i % len(actors)
		ctx := WithProjectResourceSession(summaryEditContext(WithWorkspaceReloadTrace(t.Context(), &trace), actors[actor]), tokens[actor], allowProjectFixtureMethod)
		view := views[(i/3)%len(views)]
		target := &projects[(i*31)%len(projects)]
		value := fmt.Sprintf("%0*d", 1+(i*127)%653, i+1)
		scope := MetadataRecordScope{Write: []RecordKey{{"projects", target.ID}}}
		handled, err := view.TryProjectSummary(ctx, ws, f.data.Workspace.ID, target.ID, domain.ProjectMutationInput{Summary: &value}, scope, func(b *domain.Bootstrap) error {
			if len(b.Projects) != 1 || b.Projects[0].ID != target.ID || b.Projects[0].Summary != target.Summary || b.Viewer.ID != actors[actor].ID {
				t.Fatalf("wrong preimage on edit %d", i)
			}
			b.Projects[0].Summary = value
			b.Projects[0].UpdatedAt = time.Now().UTC()
			return nil
		})
		if !handled || err != nil {
			t.Fatalf("edit %d handled=%t err=%v", i, handled, err)
		}
		target.Summary = value
	}
	if events != 96 || trace.DeltaAttempts+trace.FullAttempts != 0 {
		t.Fatalf("events=%d delta=%d full=%d", events, trace.DeltaAttempts, trace.FullAttempts)
	}
	for _, p := range projects {
		got := documentPointStoredProject(t, f, p.ID)
		if got.Summary != p.Summary || len(got.ProgressHistory) != len(p.ProgressHistory) {
			t.Fatal("lost committed data")
		}
	}
}

// A lagging view repeatedly replaces one row and forks the viewer from
// that candidate. Retire each intermediate generation before reading back.
// More than 48 distinct lenders must also exercise the copy fallback.
func TestProjectScopedSummaryBorrowedGenerations(t *testing.T) {
	ctx := WithScopedSelectionWrite(t.Context())
	projects := documentPointProjects(78, 1, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	for i := range projects {
		projects[i].Description = fmt.Sprintf("%d ", i) + strings.Repeat("x", metadataLogicalBorrowMinimum)
	}
	source, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{Projects: projects}, copyStamp{workspaceID: "summary", revision: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { source.Release() }()
	field, _, _ := metadataLogicalField("projects")
	before := metadataLogicalBorrowRefusals.Load()
	for i := range 60 {
		ordinal := (31 * i) % len(projects)
		p := &projects[ordinal]
		p.Summary = fmt.Sprintf("edit %d", i)
		scope := MetadataRecordScope{Write: []RecordKey{{"projects", p.ID}}}
		partial, err := source.Fork(ctx, domain.Bootstrap{}, domain.Bootstrap{Projects: []domain.Project{*p}}, scope, source.Stamp(), map[metadataRecordKey]int{{"projects", p.ID}: ordinal})
		if err != nil {
			t.Fatalf("project fork %d: %v", i, err)
		}
		next, err := partial.Fork(ctx, domain.Bootstrap{}, domain.Bootstrap{Viewer: domain.User{ID: fmt.Sprint(i % 5)}}, MetadataRecordScope{}, partial.Stamp())
		partial.Release()
		if err != nil {
			t.Fatalf("viewer fork %d: %v", i, err)
		}
		source.Release()
		source = next
		frame := source.fields[field]
		if _, err := frame.source.verifyChildIndexesForTesting(ctx); err != nil {
			t.Fatalf("index %d: %v", i, err)
		}
		count := 0
		err = frame.Children(ctx, func(k reflect.Value, node metadataLogicalNode) error {
			j := int(k.Int())
			count++
			if j >= len(projects) {
				t.Fatal("extra project")
			}
			if j != ordinal && i != 59 {
				return nil
			}
			v, err := node.Value(ctx, 1<<20)
			if err != nil {
				return err
			}
			got := v.Interface().(domain.Project)
			if got.ID != projects[j].ID || got.Summary != projects[j].Summary || got.Description != projects[j].Description {
				t.Fatalf("wrong project at edit %d ordinal %d", i, j)
			}
			return nil
		})
		if err != nil || count != len(projects) {
			t.Fatalf("edit %d count=%d err=%v", i, count, err)
		}
	}
	if metadataLogicalBorrowRefusals.Load() == before {
		t.Fatal("copy fallback not exercised")
	}
}
