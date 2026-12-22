package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func resourceCompactAttempt(t *testing.T, f scaleFixture) *smallRecordAttempt {
	t.Helper()
	tx := projectSplitTx(t, f)
	workspace := f.data.Workspace.URLKey
	stamp, err := readMetadataStampWithCoverage(t.Context(), tx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	owner := &ResourceRead{store: f.SQLiteStore}
	t.Cleanup(owner.Close)
	return newSmallRecordAttempt(f.SQLiteStore, tx, owner, workspace, stamp, nil)
}

func TestProjectSplitResourceCompact(t *testing.T) {
	for _, tc := range []struct {
		name    string
		compact bool
		phase   int
	}{
		{"mixedEmbedded", false, projectSplitCompact},
		{"mixedCompact", true, projectSplitCompact},
		{"complete", true, projectSplitComplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			p := domain.Project{ID: "p", Name: "unchanged", UpdatedAt: time.Date(2025, 10, 10, 2, 3, 4, 0, time.UTC), Comments: []domain.Comment{{ID: "comment", Body: "original"}}, Milestones: []domain.ProjectMilestone{{ID: "milestone", Name: "original"}}}
			f := projectCompactFixture(t, p)
			w := f.data.Workspace
			if tc.compact {
				pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, 1, time.Hour)
				if err != nil || pass.written != 1 {
					t.Fatalf("compact %+v: %v", pass, err)
				}
			}
			if tc.phase == projectSplitComplete {
				if _, err := f.db.ExecContext(ctx, "UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", tc.phase, w.ID); err != nil {
					t.Fatal(err)
				}
			}
			before := projectCompactData(t, f, p.ID)
			if tc.compact != bytes.Contains(before, []byte(projectSplitCompactKey)) {
				t.Fatal("fixture format")
			}
			head := scaleHead(t, f)
			p.UpdatedAt = time.Date(2026, 12, 20, 1, 2, 3, 0, time.UTC)
			p.Resources = []domain.ProjectResource{{ID: "new", ProjectID: p.ID, Title: "资源", PinnedTeamIDs: []string{}}}
			a := resourceCompactAttempt(t, f)
			writes := 0
			observed := WithSQLStatementObserver(ctx, func(q string) {
				if strings.Contains(q, "UPDATE workspace_metadata_records SET data=") {
					writes++
				}
				if strings.Contains(q, "workspace_content_records") && a.tx.dialect != "sqlite" {
					t.Error("unexpected child access", q)
				}
			})
			patch, err := a.prepareSplitResourcePatch(observed, p.ID, p, tc.phase)
			if err != nil {
				t.Fatal(err)
			}
			if err := a.lockArrayRecord(ctx, "projects", p.ID); err != nil {
				t.Fatal(err)
			}
			if err := patch(); err != nil {
				t.Fatal(err)
			}
			if writes != 1 || a.tx.projectSplit != nil {
				t.Fatalf("updates=%d cached=%v", writes, a.tx.projectSplit)
			}
			if err := a.tx.Commit(); err != nil {
				t.Fatal(err)
			}
			after := projectCompactData(t, f, p.ID)
			encoded, err := marshalMetadataJSON(p.Resources)
			if err != nil {
				t.Fatal(err)
			}
			want := bytes.Replace(before, []byte(`"resources":null`), append([]byte(`"resources":`), encoded...), 1)
			// A child may have the same timestamp as its parent.
			// Use a distinct parent timestamp as the byte-level oracle.
			want = bytes.Replace(want, []byte(`"updatedAt":"2025-10-10T02:03:04Z"`), []byte(`"updatedAt":"2026-12-20T01:02:03Z"`), 1)
			if !bytes.Equal(want, after) || bytes.Equal(before, after) {
				t.Fatalf("unexpected parent bytes, size %d want %d", len(after), len(want))
			}
			page, err := f.ReadCommittedChanges(ctx, w.ID, head, 4, MetadataRecordPageMaxBytes)
			if err != nil || page.ResyncRequired || page.HasMore || len(page.Transactions) != 1 {
				t.Fatalf("page %+v: %v", page, err)
			}
			change := page.Transactions[0]
			if len(change.Invalidations) != 0 || len(change.Records) != 1 || change.Records[0].Key != (RecordKey{Kind: "projects", ID: p.ID}) {
				t.Fatalf("unexpected child delta %+v", change)
			}
			tx := projectSplitTx(t, f)
			owner := &ResourceRead{store: f.SQLiteStore}
			defer owner.Close()
			var expanded bytes.Buffer
			if err := owner.writeExpandedProject(ctx, tx, w.URLKey, p.ID, tc.phase, &expanded); err != nil {
				t.Fatal(err)
			}
			var got domain.Project
			if err := json.Unmarshal(expanded.Bytes(), &got); err != nil || len(got.Comments) != 1 || got.Comments[0].Body != "original" || len(got.Milestones) != 1 || got.Milestones[0].Name != "original" || len(got.Resources) != 1 || got.Resources[0].Title != "资源" {
				t.Fatalf("lost project data: %v", err)
			}
		})
	}
}

func TestProjectSplitResourceCompactFence(t *testing.T) {
	p := domain.Project{ID: "p", Name: "before"}
	f := projectCompactFixture(t, p)
	w := f.data.Workspace
	for _, change := range []string{"checkpoint", "phase", "version", "generation", "completeEmbedded"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			a := resourceCompactAttempt(t, f)
			tx := a.tx
			phase := projectSplitCompact
			if change == "completeEmbedded" {
				phase = projectSplitComplete
			}
			patch, err := a.prepareSplitResourcePatch(ctx, p.ID, p, phase)
			if change == "completeEmbedded" {
				if patch != nil || !errors.Is(err, errProjectSplitMismatch) {
					t.Fatalf("embedded in phase 5: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "checkpoint":
				_, err = tx.ExecContext(ctx, "UPDATE project_split_state SET checkpoint=? WHERE workspace_id=?", p.ID, w.ID)
			case "phase":
				_, err = tx.ExecContext(ctx, "UPDATE project_split_state SET phase=? WHERE workspace_id=?", projectSplitComplete, w.ID)
			case "version":
				_, err = tx.ExecContext(ctx, "UPDATE record_versions SET version=version+1 WHERE workspace_key=? AND field='projects' AND record_key=?", w.URLKey, p.ID)
			case "generation":
				_, err = tx.ExecContext(ctx, "UPDATE record_journal_mode SET generation=? WHERE id=1", "different")
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := a.lockArrayRecord(ctx, "projects", p.ID); err != nil {
				t.Fatal(err)
			}
			if err := patch(); !errors.Is(err, ErrConcurrentWrite) || tx.metadataWritten {
				t.Fatalf("stale patch %v wrote=%v", err, tx.metadataWritten)
			}
		})
	}
}

func TestProjectSplitResourceCompactRanges(t *testing.T) {
	const marker = `"_flowProjectSplit":"v1:00000000ffffffff00000000260000000000000000"`
	const prefix = `{"position":-0,"summary":"\u003c", `
	const id = `"id" : "p"`
	const tail = `, "teamIds":null,` + marker + ` }`
	for _, tc := range []struct{ before, want string }{
		{id, id + `,"resources":[],"updatedAt":"now"`},
		{`"resources" : null,` + id, `"resources" : [],` + id + `,"updatedAt":"now"`},
		{id + `,"updatedAt": "old"`, id + `,"resources":[],"updatedAt": "now"`},
		{`"updatedAt":null,` + id + `,"resources":null`, `"updatedAt":"now",` + id + `,"resources":[]`},
	} {
		raw := prefix + tc.before + tail
		part := projectSplitExactTestPart(raw)
		index, err := projectSplitCompactHeader(t.Context(), part, "p", projectSplitComplete)
		if err != nil {
			t.Fatal(err)
		}
		var got strings.Builder
		var off int64
		for _, r := range index.resourceRanges() {
			start := r.offset - part.start
			got.WriteString(raw[off:start])
			got.WriteString(r.prefix)
			if r.field == "resources" {
				got.WriteString("[]")
			} else {
				got.WriteString(`"now"`)
			}
			off = start + r.size
		}
		got.WriteString(raw[off:])
		if want := prefix + tc.want + tail; got.String() != want {
			t.Fatalf("got %s want %s", got.String(), want)
		}
	}
}

// Moving one space changes the byte offsets without changing the length.
// A revision fence must reject the prepared ranges even if the resulting
// bytes would still be valid JSON. Exercise the disk path at the same time.
func TestProjectSplitResourceCompactSameLength(t *testing.T) {
	ctx := t.Context()
	p := domain.Project{ID: "p"}
	f := projectCompactFixture(t, p)
	w := f.data.Workspace
	prefix := `{"id":"p","teamIds":[],"description":"` + strings.Repeat("x", MetadataRecordPageMaxBytes) + `",`
	tail := `,"updatedAt":"2026-01-01T00:00:00Z","_flowProjectSplit":"v1:ffffffffffffffffffffffff000000000000000000"}`
	first := []byte(prefix + `"resources": null` + tail)
	moved := []byte(prefix + `"resources":null ` + tail)
	if len(first) != len(moved) {
		t.Fatal("invalid equal-size fixture")
	}
	put := func(tx *sqlTx, raw []byte) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key=?", raw, w.URLKey, p.ID); err != nil {
			t.Fatal(err)
		}
	}
	a := resourceCompactAttempt(t, f)
	tx := a.tx
	put(tx, first)
	stamp, err := readMetadataStampWithCoverage(ctx, tx, w.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	a.base = stamp
	disk := metadataLogicalDiskUsed.Load()
	patch, err := a.prepareSplitResourcePatch(ctx, p.ID, p, projectSplitCompact)
	if err != nil {
		t.Fatal(err)
	}
	if metadataLogicalDiskUsed.Load() != disk {
		t.Fatal("private parent spool survived preparation")
	}
	put(tx, moved)
	// Force the version delta for capture modes which defer it to flush.
	if _, err := tx.ExecContext(ctx, "UPDATE record_versions SET version=version+1 WHERE workspace_key=? AND field='projects' AND record_key=?", w.URLKey, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := a.lockArrayRecord(ctx, "projects", p.ID); err != nil {
		t.Fatal(err)
	}
	if err := patch(); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("accepted moved field: %v", err)
	}
	var current []byte
	if err := tx.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", w.URLKey, p.ID).Scan(&current); err != nil || !bytes.Equal(current, moved) {
		t.Fatalf("overwrote replacement: %v", err)
	}
}
