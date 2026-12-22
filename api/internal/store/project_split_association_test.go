package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectSplitAssociationPublish(t *testing.T) {
	f, view, ws := summaryCompactFixture(t)
	const id = summaryProjectID
	var events []domain.RealtimeEvent
	var hooks []domain.DomainEvent
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { events = append(events, event) })
	view.SetWebhookSink(func(_ string, event domain.DomainEvent) { hooks = append(hooks, event) })
	defer f.db.SetMaxOpenConns(f.db.Stats().MaxOpenConnections)
	f.db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(ContextWithActor(t.Context(), f.data.Viewer), 20*time.Second)
	defer cancel()
	var previous domain.Project
	if err := json.Unmarshal(projectCompactData(t, f, id), &previous); err != nil {
		t.Fatal(err)
	}
	check := func(p domain.Project, installed bool, resources ...string) {
		t.Helper()
		if p.ID != id || len(p.Comments) != 1 || p.Comments[0].Body != "original" || len(p.Milestones) != 1 || p.Milestones[0].Name != "original" ||
			len(p.DescriptionRevisions) != 1 || p.DescriptionRevisions[0].Description != "earlier" {
			t.Fatal("project associations lost")
		}
		if installed {
			if len(p.ProgressHistory) != 1 || p.ProgressHistory[0].Value != 7 {
				t.Fatal("installed project lost progress")
			}
		} else if progressPresence(&p) != 0 {
			t.Fatal("event includes progress")
		}
		requirePointResources(t, p, resources...)
	}
	for i, typ := range []string{"project.resource_created", "project.resource_deleted"} {
		var trace WorkspaceReloadTrace
		attempt := WithWorkspaceReloadTrace(ctx, &trace)
		var ids []string
		var err error
		if i == 0 {
			ids = []string{"new"}
			err = pointProjectAdd(attempt, view, ws, id, "new", nil)
		} else {
			if err := view.ReloadWorkspace(ctx, ws); err != nil {
				t.Fatal(err)
			}
			err = pointProjectRemove(attempt, view, ws, id, "new")
		}
		if err != nil || len(events) != i+1 || len(hooks) != i+1 || events[i].Type != typ || events[i].ID != hooks[i].ID || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
			t.Fatalf("%s realtime=%d hooks=%d trace=%+v err=%v", typ, len(events), len(hooks), trace, err)
		}
		for _, raw := range [][]byte{events[i].Payload, hooks[i].Snapshot} {
			var event struct{ Entity domain.Project }
			if err := json.Unmarshal(raw, &event); err != nil {
				t.Fatal(err)
			}
			check(event.Entity, false, ids...)
		}
		raw := projectCompactData(t, f, id)
		if !bytes.Contains(raw, []byte(projectSplitCompactKey)) || bytes.Contains(raw, []byte("summary-comment")) || bytes.Contains(raw, []byte("summary-revision")) || bytes.Contains(raw, []byte("summary-milestone")) {
			t.Fatal("resource patch expanded physical project")
		}
		var after domain.Project
		if err := json.Unmarshal(raw, &after); err != nil {
			t.Fatal(err)
		}
		requirePointResources(t, after, ids...)
		want := aggregatePreviousValues(domain.Bootstrap{Projects: []domain.Project{previous}}, domain.Bootstrap{Projects: []domain.Project{after}}, id)
		if len(want) == 0 || !bytes.Equal(hooks[i].PreviousValues, want) {
			t.Fatalf("%s invalid resource preimage: %s want %s", typ, hooks[i].PreviousValues, want)
		}
		previous = after
		source, err := view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		data, err := source.Select(ctx, MetadataRecordScope{Read: []RecordKey{{Kind: "projects", ID: id}}}, 2<<20)
		behind := source.behind.Load()
		source.Release()
		if err != nil || len(data.Projects) != 1 || behind != (i == 0) {
			t.Fatalf("%s projects=%d behind=%t err=%v", typ, len(data.Projects), behind, err)
		}
		check(data.Projects[0], true, ids...)
	}
}

func TestProjectSplitAssociationReject(t *testing.T) {
	f, view, ws := summaryCompactFixture(t)
	const id = summaryProjectID
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	// Credential-bound edits require an exact installation before the
	// authorization check. Observe only the denied request, not cold setup.
	if err := view.ReloadWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	var seen splitDetailLookups
	denied := WithProjectResourceCredential(ctx, domain.APIKey{}, nil)
	if err := pointProjectAdd(seen.observe(denied), view, ws, id, "denied", func() error {
		t.Fatal("unauthorized callback")
		return nil
	}); !errors.Is(err, ErrAuthForbidden) || seen != (splitDetailLookups{}) {
		t.Fatalf("denied read=%+v err=%v", seen, err)
	}
	tx := projectSplitTx(t, f)
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", ws, projectCommentKind, id, "summary-comment"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	before, head := projectCompactData(t, f, id), scaleHead(t, f)
	view.SetRealtimeSink(func(string, domain.RealtimeEvent) { t.Error("published with missing child") })
	if err := pointProjectAdd(ctx, view, ws, id, "missing", nil); !errors.Is(err, errProjectChildRows) {
		t.Fatalf("missing comment: %v", err)
	}
	if !bytes.Equal(before, projectCompactData(t, f, id)) || scaleHead(t, f) != head {
		t.Fatal("failed mutation advanced project")
	}
}
