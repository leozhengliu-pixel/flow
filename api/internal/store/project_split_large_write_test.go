package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Exercise the real framed-body kernels: the description must not be
// decoded along with the child projections, even for a first insert.
func TestProjectSplitLargeWrite(t *testing.T) {
	for _, mode := range []string{"insert", "mixed", "compact", "complete", "merge", "changed", "rollback", "overflow", "mysql-snapshot"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			base := domain.Project{ID: "large", TeamIDs: []string{"t"}, Description: strings.Repeat("x", largeRowNodeCost+1),
				Comments:             []domain.Comment{{ID: "comment", Body: "alpha"}},
				Milestones:           []domain.ProjectMilestone{{ID: "mile", Name: "start"}},
				DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "revision", Description: "prior"}},
				ProgressHistory:      []domain.ProjectProgressHistoryPoint{{Date: time.Unix(86400, 0).UTC(), Value: 1}}}
			peer := base
			peer.Comments = []domain.Comment{{ID: "comment", Body: "bravo"}}
			next := base
			next.Milestones = []domain.ProjectMilestone{{ID: "mile", Name: "after"}}
			want := next
			var initial []domain.Project
			if mode != "insert" {
				initial = []domain.Project{base}
			}
			if mode == "merge" {
				initial = []domain.Project{peer}
				want.Comments = peer.Comments
			}
			if mode == "rollback" {
				next.Comments = nil
			}
			f := projectCompactFixture(t, initial...)
			ws := f.data.Workspace.URLKey
			if mode == "mysql-snapshot" && f.dialect != "mysql" {
				t.Skip("requires independent current and snapshot reads on MySQL")
			}
			phase := projectSplitCompact
			var original []byte
			if mode != "insert" {
				if mode != "mixed" {
					splitDetailCompactOne(t, f)
				}
				if mode == "complete" {
					phase = projectSplitComplete
					splitDetailCompactPhase(t, f, phase)
				}
				if mode == "overflow" {
					seed := projectSplitTx(t, f)
					raw, release, err := seed.compactReplacement(ctx, base.ID, ^uint64(0), splitWriteRecord(t, base).data)
					if err != nil {
						release()
						t.Fatal(err)
					}
					_, err = seed.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key=?", raw, ws, base.ID)
					release()
					if err != nil {
						t.Fatal(err)
					}
					if err := seed.Commit(); err != nil {
						t.Fatal(err)
					}
				}
				original = projectCompactData(t, f, base.ID)
			}
			head := scaleHead(t, f)
			frames, err := newMetadataLogicalBuilder(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer frames.Close()
			node := func(v any) metadataLogicalNode {
				t.Helper()
				out, err := frames.writeValue(reflect.ValueOf(v), 0, false)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			directory, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{Workspace: f.data.Workspace, Users: f.data.Users}, copyStamp{workspaceID: f.data.Workspace.ID})
			if err != nil {
				t.Fatal(err)
			}
			defer directory.Release()
			work := &ResourceRead{store: f.SQLiteStore}
			defer work.Close()
			field, ok := metadataFieldByName("projects")
			if !ok {
				t.Fatal("missing projects field")
			}
			var tx *sqlTx
			if mode == "mysql-snapshot" {
				// Freeze the old snapshot, then change only a child with the
				// same encoded length on another connection. FOR UPDATE now
				// sees the new header, but ordinary reads still see old children.
				tx, err = f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if _, _, err := f.projectSplitParentHead(ctx, tx, ws, base.ID, "", ""); err != nil {
					t.Fatal(err)
				}
				other := projectSplitTx(t, f)
				if err := writeMetadataRecordRow(ctx, other, ws, metadataRecordKey{"projects", peer.ID}, splitWriteRecord(t, peer), nil); err != nil {
					t.Fatal(err)
				}
				if err := other.Commit(); err != nil {
					t.Fatal(err)
				}
				current := projectCompactData(t, f, base.ID)
				if len(current) != len(original) || bytes.Equal(original, current) {
					t.Fatal("peer must advance serial in place")
				}
				original = current
				head = scaleHead(t, f)
			} else {
				tx = projectSplitTx(t, f)
			}
			plan := legacyMetadataWritePlan{store: f.SQLiteStore, tx: tx, workspace: ws, workspaceID: f.data.Workspace.ID, work: work, frames: frames, actual: directory, requested: directory}
			fields := legacyMetadataWriteField{field: field, before: node([]domain.Project{base}), next: node([]domain.Project{next}), rows: []legacyMetadataWriteRow{{id: base.ID, next: node(next), changed: true}}}
			row := &fields.rows[0]
			if mode != "insert" {
				row.before = node(base)
				handled, err := plan.rebaseLargeRow(ctx, &fields, 0)
				if mode == "mysql-snapshot" || mode == "overflow" {
					expected := ErrConcurrentWrite
					if mode == "overflow" {
						expected = errProjectSplitMismatch
					}
					if !handled || !errors.Is(err, expected) {
						t.Fatalf("unexpected rebase handled=%v err=%v", handled, err)
					}
					if err := tx.Commit(); !errors.Is(err, expected) {
						t.Fatalf("commit returned %v", err)
					}
					if scaleHead(t, f) != head || !bytes.Equal(original, projectCompactData(t, f, base.ID)) {
						t.Fatal("rejected rebase changed state")
					}
					return
				}
				if err != nil || !handled || row.deleted {
					t.Fatalf("rebase handled=%v err=%v", handled, err)
				}
				if mode == "changed" {
					// A same-length child edit after rebase invalidates the proof,
					// even if it originates within this transaction.
					if err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", peer.ID}, splitWriteRecord(t, peer), nil); err != nil {
						t.Fatal(err)
					}
				}
			}
			if mode == "merge" {
				v, err := row.next.Value(ctx, metadataWorkBytes())
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(v.Interface().(domain.Project).Comments, peer.Comments) {
					t.Fatal("local merge lost peer comment")
				}
			}
			reads := 0
			observed := WithSQLStatementObserver(ctx, func(q string) {
				if strings.HasPrefix(q, "SELECT ") && strings.Contains(q, "SUBSTR(") && strings.Contains(q, " FROM workspace_metadata_records ") {
					reads++
				}
			})
			handled, err := plan.writeLargeRow(observed, &fields, row, 0)
			if !handled {
				t.Fatal("large row not selected")
			}
			if mode == "changed" || mode == "rollback" {
				expected := ErrConcurrentWrite
				if mode == "rollback" {
					expected = errProjectChildRows
				}
				if !errors.Is(err, expected) {
					t.Fatalf("write returned %v", err)
				}
				if err := tx.Commit(); !errors.Is(err, expected) {
					t.Fatalf("commit returned %v", err)
				}
				if scaleHead(t, f) != head || !bytes.Equal(original, projectCompactData(t, f, base.ID)) {
					t.Fatal("failed replacement visible")
				}
				checkProjectChildRows(t, f, base)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if mode == "compact" && reads != 0 {
				t.Fatalf("locked project reread in %d chunks", reads)
			}
			physical := projectCompactData(t, f, base.ID)
			if !bytes.Contains(physical, []byte(projectSplitCompactKey)) || bytes.Contains(physical, []byte(`"comments":`)) || bytes.Contains(physical, []byte(`"mile"`)) {
				t.Fatal("expected compact project")
			}
			if mode == "compact" || mode == "complete" || mode == "merge" {
				if len(physical) != len(original) || bytes.Equal(physical, original) {
					t.Fatal("same-length child edit did not advance serial")
				}
			}
			tx = projectSplitTx(t, f)
			defer tx.Rollback()
			var out bytes.Buffer
			if err := work.writeExpandedProject(ctx, tx, ws, base.ID, phase, &out); err != nil {
				t.Fatal(err)
			}
			var got domain.Project
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(splitWriteRecord(t, got).data, splitWriteRecord(t, want).data) {
				t.Fatal("stored logical project differs from merge")
			}
		})
	}
}
