package store

import (
	"bytes"
	"encoding/json"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitCompactCanonical(t *testing.T) {
	ctx := t.Context()
	p := domain.Project{ID: "compact", TeamIDs: []string{"team"}, Milestones: []domain.ProjectMilestone{{ID: "m1", Name: "one"}, {ID: "m2", Name: "two"}}}
	f := projectCompactFixture(t, p)
	ws := f.data.Workspace.URLKey
	k := metadataRecordKey{"projects", p.ID}
	write := func() {
		t.Helper()
		tx := projectSplitTx(t, f)
		if err := writeMetadataRecordRow(ctx, tx, ws, k, splitWriteRecord(t, p), nil); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	var last int64
	var size int
	check := func() {
		t.Helper()
		raw := projectCompactData(t, f, p.ID)
		if !bytes.Contains(raw, []byte(projectSplitCompactKey)) || bytes.Contains(raw, []byte(`"milestones":`)) {
			t.Fatal("expected compact parent")
		}
		if size != 0 && len(raw) != size {
			t.Fatalf("size %d -> %d", size, len(raw))
		}
		size = len(raw)
		tx := projectSplitTx(t, f)
		defer tx.Rollback()
		_, v, err := f.projectSplitParentHead(ctx, tx, ws, p.ID, "", "")
		if err != nil || v <= last {
			t.Fatalf("version %d -> %d err=%v", last, v, err)
		}
		last = v
		owner := &ResourceRead{store: f.SQLiteStore}
		defer owner.Close()
		var out bytes.Buffer
		if err := owner.writeExpandedProject(ctx, tx, ws, p.ID, projectSplitCompact, &out); err != nil {
			t.Fatal(err)
		}
		var got domain.Project
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(splitWriteRecord(t, got).data, splitWriteRecord(t, p).data) {
			t.Fatal("logical project changed")
		}
	}
	write()
	check()
	p.Milestones[0].Name = "uno"
	write()
	check()
	p.Milestones[0], p.Milestones[1] = p.Milestones[1], p.Milestones[0]
	write()
	check()
	p.Comments = []domain.Comment{{ID: "c1", Body: "first"}}
	write()
	check()
	before := projectCompactData(t, f, p.ID)
	bad := splitWriteRecord(t, p)
	bad.data = bytes.Replace(bad.data, []byte(`"id":"c1"`), []byte(`"id":"c1","unknown":true`), 1)
	tx := projectSplitTx(t, f)
	if err := writeMetadataRecordRow(ctx, tx, ws, k, bad, nil); err == nil || tx.writeErr == nil {
		t.Fatal("lossy input accepted")
	}
	tx.Rollback()
	if !bytes.Equal(before, projectCompactData(t, f, p.ID)) {
		t.Fatal("failed write replaced parent")
	}
	tx = projectSplitTx(t, f)
	if err := deleteMetadataRecordRow(ctx, tx, ws, k); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	write()
	check()
}
