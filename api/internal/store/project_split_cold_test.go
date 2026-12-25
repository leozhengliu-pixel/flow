package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func checkColdProjects(t *testing.T, f scaleFixture, tx *sqlTx, want ...domain.Project) {
	t.Helper()
	view := scaleResidentProbe(f.SQLiteStore)
	ctx, release, err := view.admitMetadataWork(t.Context(), 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if tx == nil {
		tx, err = f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
	}
	workspace := f.data.Workspace.URLKey
	source, err := view.readRawMetadataLogicalSourceValidated(ctx, tx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil || source.Stamp() != stamp {
		t.Fatalf("different snapshot: %v", err)
	}
	data, err := source.Select(ctx, MetadataRecordScope{Fields: []string{"projects"}}, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(data.Projects)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := json.Marshal(want)
	if err != nil || !bytes.Equal(got, expected) {
		t.Fatalf("logical project mismatch, got %d bytes, expected %d bytes: %v", len(got), len(expected), err)
	}
	if _, err := view.readColdPublishState(ctx, tx, workspace); !errors.Is(err, errColdPublishInexact) {
		t.Fatalf("independent children were eligible for a manifest diff: %v", err)
	}
	// Simulate a remembered generation from before the phase transition.
	// A phase change need not invalidate its stored stamp.
	key := coldLabelCacheKey{view.metadataResidency, workspace}
	if old := replaceKnownPublication(key, source, &coldPublishState{stamp: stamp}); old != nil {
		old.Release()
	}
	defer forgetColdPublications(key.residency, workspace)
	if !view.coldPublicationKnown(workspace) {
		t.Fatal("missing known source")
	}
	owner := &ResourceRead{store: view}
	defer owner.Close()
	derived, ok, err := view.snapshotSourceFromKnown(ctx, tx, snapshotRecoveryKey{workspace: workspace, stamp: stamp}, owner)
	if derived != nil {
		derived.Release()
	}
	if err != nil || ok || derived != nil {
		t.Fatalf("reused same-stamp publication: %v", err)
	}
}

func TestProjectSplitColdMixedAndMoved(t *testing.T) {
	a := domain.Project{ID: "a", Name: "Alpha", Comments: []domain.Comment{{ID: "c", Body: "before"}},
		DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "r", Description: "prior"}},
		Milestones:           []domain.ProjectMilestone{{ID: "a1", Name: "M1"}},
		ProgressHistory:      []domain.ProjectProgressHistoryPoint{{Value: 0.5}}}
	b := domain.Project{ID: "b", Name: "Beta", Comments: []domain.Comment{}, Milestones: []domain.ProjectMilestone{{ID: "b1", Name: "M2"}}}
	f := projectCompactFixture(t, a, b)
	ctx, w := t.Context(), f.data.Workspace
	for _, id := range []string{"a", "b"} {
		pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, 1, time.Millisecond)
		if err != nil || pass.written != 1 {
			t.Fatalf("compact %s: %+v %v", id, pass, err)
		}
		checkProjectCompactState(t, f, id)
		checkColdProjects(t, f, nil, a, b)
	}
	if _, err := f.db.ExecContext(ctx, "UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", projectSplitComplete, w.ID); err != nil {
		t.Fatal(err)
	}
	oldA, oldB := projectCompactData(t, f, "a"), projectCompactData(t, f, "b")
	nextA, nextB := a, b
	nextA.Comments = []domain.Comment{{ID: "c", Body: "after"}}
	nextA.Milestones, nextB.Milestones = b.Milestones, a.Milestones
	// The network databases allow a writer to commit while a reader
	// stays pinned. The old reader must still see both original projects.
	var pinned *sqlTx
	if f.dialect != "sqlite" {
		var err error
		pinned, err = f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer pinned.Rollback()
		if _, err := readMetadataStamp(ctx, pinned, w.URLKey); err != nil {
			t.Fatal(err)
		}
	}
	tx := projectSplitTx(t, f)
	if err := f.writeProjectChildRows(ctx, tx, w.URLKey, &a, &nextA); err != nil {
		t.Fatal(err)
	}
	if err := f.writeProjectMilestoneRows(ctx, tx, w.URLKey, &a, &nextA); err != nil {
		t.Fatal(err)
	}
	if err := f.writeProjectMilestoneRows(ctx, tx, w.URLKey, &b, &nextB); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	head := scaleHead(t, f)
	if pinned != nil {
		checkColdProjects(t, f, pinned, a, b)
		if err := pinned.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	checkColdProjects(t, f, nil, nextA, nextB)
	if head != scaleHead(t, f) || !bytes.Equal(oldA, projectCompactData(t, f, "a")) || !bytes.Equal(oldB, projectCompactData(t, f, "b")) {
		t.Fatal("changed the physical parents or wrote the journal while reading")
	}
}

func TestProjectSplitColdRefusesIncomplete(t *testing.T) {
	p := domain.Project{ID: "a", Comments: []domain.Comment{{ID: "first"}}, Milestones: []domain.ProjectMilestone{{ID: "mile"}}}
	f := projectCompactFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, 1, time.Millisecond)
	if err != nil || pass.written != 1 {
		t.Fatal(pass, err)
	}
	checkColdProjects(t, f, nil, p)
	for _, name := range []string{"body identity", "comment", "milestone", "orphan", "progress"} {
		t.Run(name, func(t *testing.T) {
			view := scaleResidentProbe(f.SQLiteStore)
			ctx, release, err := view.admitMetadataWork(t.Context(), 2<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			tx := projectSplitTx(t, f)
			defer tx.Rollback()
			switch name {
			case "body identity":
				old := projectCompactData(t, f, p.ID)
				raw := bytes.Replace(old, []byte(`"id":"a"`), []byte(`"id":"b"`), 1)
				if bytes.Equal(raw, old) {
					t.Fatal("missing project ID")
				}
				journalScalePut(t, tx, w.URLKey, "projects", "a", json.RawMessage(raw))
			case "comment", "progress":
				kind := projectCommentKind
				if name == "progress" {
					kind = projectProgressKind
				}
				_, err = tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=?", w.URLKey, kind, p.ID)
			case "milestone":
				_, err = tx.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", w.URLKey, projectMilestoneField, projectMilestoneKey(p.ID, "mile").ID)
			case "orphan":
				err = f.writeProjectChildRows(ctx, tx, w.URLKey, nil, &domain.Project{ID: "absent", Comments: []domain.Comment{{ID: "extra"}}})
			}
			if err != nil {
				t.Fatal(err)
			}
			source, err := view.readRawMetadataLogicalSourceValidated(ctx, tx, w.URLKey)
			if source != nil {
				source.Release()
			}
			if source != nil || err == nil {
				t.Fatalf("accepted %s", name)
			}
		})
	}
}

func TestProjectSplitColdLostPhase(t *testing.T) {
	// Without a milestone the manifest coverage query cannot detect a
	// missing phase row. Content rows alone are outside its input.
	p := domain.Project{ID: "a", Comments: []domain.Comment{{ID: "child"}}}
	f := projectCompactFixture(t, p)
	w := f.data.Workspace
	pass, err := f.runProjectCompactPass(t.Context(), w.URLKey, w.ID, 1, time.Millisecond)
	if err != nil || pass.written != 1 {
		t.Fatal(pass, err)
	}
	view := scaleResidentProbe(f.SQLiteStore)
	ctx, release, err := view.admitMetadataWork(t.Context(), 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM project_split_state WHERE workspace_id=?", w.ID); err != nil {
		t.Fatal(err)
	}
	source, err := view.readRawMetadataLogicalSourceValidated(ctx, tx, w.URLKey)
	if source != nil {
		source.Release()
	}
	if source != nil || !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("lost phase silently dropped project content: %v", err)
	}
}
