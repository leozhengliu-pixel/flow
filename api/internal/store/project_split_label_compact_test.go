package store

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

func projectLabelCompactFixture(t *testing.T, compact bool) (scaleFixture, domain.Project) {
	t.Helper()
	p := domain.Project{
		ID: "project", Name: "original", LabelIDs: []string{"remove", "keep"},
		Comments:             []domain.Comment{{ID: "comment", Body: "before"}},
		DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "revision", Description: "prior"}},
		Milestones:           []domain.ProjectMilestone{{ID: "mile", Name: "target"}},
		ProgressHistory:      []domain.ProjectProgressHistoryPoint{{Value: 0.5}},
	}
	f := projectCompactFixture(t, p)
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, f.data.Workspace.URLKey, "labels", "remove", domain.IssueLabel{ID: "remove", Name: "Gone", Scope: "Workspace", ResourceType: "project"})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if compact {
		splitDetailCompactOne(t, f)
	}
	return f, p
}

func TestProjectSplitLabelCompact(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		compact, complete, behind bool
	}{
		{"mixedEmbedded", false, false, false},
		{"mixedCompact", true, false, false},
		{"complete", true, true, false},
		{"peer", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f, p := projectLabelCompactFixture(t, tc.compact)
			ws := f.data.Workspace.URLKey
			if tc.complete {
				splitDetailCompactPhase(t, f, projectSplitComplete)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			if tc.behind {
				// Same-length child update after this replica's installation.
				p.Comments[0].Body = "newest"
				tx := projectSplitTx(t, f)
				if err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", p.ID}, splitWriteRecord(t, p), nil); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			before := projectCompactData(t, f, p.ID)
			if bytes.Contains(before, []byte(projectSplitCompactKey)) != tc.compact {
				t.Fatal("wrong fixture shape")
			}
			check := func(got domain.Project) {
				t.Helper()
				if got.ID != p.ID || got.Name != p.Name || len(got.Comments) != 1 || got.Comments[0].Body != p.Comments[0].Body ||
					len(got.DescriptionRevisions) != 1 || got.DescriptionRevisions[0].Description != "prior" ||
					len(got.Milestones) != 1 || got.Milestones[0].Name != "target" ||
					len(got.ProgressHistory) != 1 || got.ProgressHistory[0].Value != 0.5 {
					t.Fatal("incomplete or stale project")
				}
			}
			calls, events := 0, 0
			view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
			err := view.MutateLabelDeletion(ctx, ws, "label.deleted", "remove", false, func(data *domain.Bootstrap) error {
				if len(data.Projects) == 1 {
					calls++
					check(data.Projects[0])
					// The callback is only allowed to change label references.
					data.Projects[0].Name = "ignored"
					data.Projects[0].Comments[0].Body = "ignored"
				}
				return removeTestLabel("remove")(data)
			})
			if err != nil || calls != 1 || events != 1 {
				t.Fatalf("calls=%d events=%d err=%v", calls, events, err)
			}
			want := bytes.Replace(before, []byte(`"labelIds":["remove","keep"]`), []byte(`"labelIds":["keep"]`), 1)
			if bytes.Equal(want, before) || !bytes.Equal(want, projectCompactData(t, f, p.ID)) {
				t.Fatal("label patch changed the parent outside labelIds")
			}
			source, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Release()
			if source.behind.Load() != tc.behind {
				t.Fatalf("incorrectly certified label patch, behind=%v", source.behind.Load())
			}
			data, err := source.Select(ctx, MetadataRecordScope{Fields: []string{"projects"}}, 2<<20)
			if err != nil || len(data.Projects) != 1 || !slices.Equal(data.Projects[0].LabelIDs, []string{"keep"}) {
				t.Fatalf("installed label patch: %v", err)
			}
			check(data.Projects[0])
			if !tc.behind {
				coldIncrementalAssertExact(t, f, view, ws, "compact label cascade")
			}
		})
	}
}

func TestProjectSplitLabelCompactRejectsMissingChild(t *testing.T) {
	ctx := t.Context()
	f, p := projectLabelCompactFixture(t, true)
	ws := f.data.Workspace.URLKey
	view := coldIncrementalReloadedView(t, f, ws)
	if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=?", ws, projectCommentKind, p.ID); err != nil {
		t.Fatal(err)
	}
	before, head := projectCompactData(t, f, p.ID), scaleHead(t, f)
	calls, events := 0, 0
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
	err := view.MutateLabelDeletion(ctx, ws, "label.deleted", "remove", false, func(data *domain.Bootstrap) error {
		calls += len(data.Projects)
		return removeTestLabel("remove")(data)
	})
	if !errors.Is(err, errProjectChildRows) || calls != 0 || events != 0 || !bytes.Equal(before, projectCompactData(t, f, p.ID)) || scaleHead(t, f) != head {
		t.Fatalf("broken cascade calls=%d events=%d err=%v", calls, events, err)
	}
	var count int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='labels' AND record_key='remove'", ws).Scan(&count); err != nil || count != 1 {
		t.Fatalf("label removal was not rolled back: count=%d err=%v", count, err)
	}
}
