package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitLargeInsert(t *testing.T) {
	for _, mode := range []string{"insert", "deleted", "changed", "reuse", "retry", "first"} {
		t.Run(mode, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ctx, ws := t.Context(), f.data.Workspace.URLKey
			enableProjectSplitWrites(t, f)
			before := domain.Project{ID: "large", Description: strings.Repeat("x", largeRowNodeCost+1), Comments: []domain.Comment{{ID: "base"}}}
			next := before
			next.Summary = "ours"
			next.Comments = []domain.Comment{{ID: "base"}, {ID: "our-comment"}}
			peer := before
			peer.Comments = []domain.Comment{{ID: "peer"}}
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
			dir, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{Workspace: f.data.Workspace, Users: f.data.Users}, copyStamp{workspaceID: f.data.Workspace.ID})
			if err != nil {
				t.Fatal(err)
			}
			defer dir.Release()
			work := &ResourceRead{store: f.SQLiteStore}
			defer work.Close()
			field, ok := metadataFieldByName("projects")
			if !ok {
				t.Fatal("missing projects field")
			}
			first := mode == "insert" || mode == "first"
			var original []domain.Project
			if !first {
				original = []domain.Project{before}
				tx := projectSplitTx(t, f)
				if err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", before.ID}, splitWriteRecord(t, before), nil); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			head := scaleHead(t, f)
			tx := projectSplitTx(t, f)
			var survivor *domain.Project
			if !first {
				survivor = &before
			}
			commitPeer := func() {
				t.Helper()
				other := projectSplitTx(t, f)
				if err := writeMetadataRecordRow(ctx, other, ws, metadataRecordKey{"projects", before.ID}, splitWriteRecord(t, peer), nil); err != nil {
					t.Fatal(err)
				}
				if err := other.Commit(); err != nil {
					t.Fatal(err)
				}
				head = scaleHead(t, f)
				survivor = &peer
			}
			plan := legacyMetadataWritePlan{store: f.SQLiteStore, tx: tx, workspace: ws, workspaceID: f.data.Workspace.ID, work: work, frames: frames, actual: dir, requested: dir}
			fields := legacyMetadataWriteField{field: field, before: node(original), next: node([]domain.Project{next})}
			if first {
				rows, handled, e := plan.largeRowFirstRecords(ctx, &fields)
				if e != nil || !handled || len(rows) != 1 {
					t.Fatalf("first rows %v %v %d", e, handled, len(rows))
				}
				if mode == "insert" {
					if tx.dialect == "sqlite" {
						// SQLite cannot upgrade a stale reader. Inject the peer
						// in this transaction after the empty-field check.
						journalScalePut(t, tx, ws, "projects", before.ID, peer)
					} else {
						commitPeer()
					}
				}
				err = plan.writeLargeRowFirstRecords(ctx, &fields, rows)
			} else {
				fields.rows = []legacyMetadataWriteRow{{id: before.ID, before: node(before), next: node(next), changed: true}}
				handled, e := plan.rebaseLargeRow(ctx, &fields, 0)
				if e != nil || !handled || fields.rows[0].deleted {
					t.Fatalf("rebase %t %v", handled, e)
				}
				switch mode {
				case "deleted":
					if e := deleteMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", before.ID}); e != nil {
						t.Fatal(e)
					}
				case "retry":
					if e := tx.Rollback(); e != nil {
						t.Fatal(e)
					}
					commitPeer()
					tx = projectSplitTx(t, f)
					plan.tx = tx
				case "changed":
					journalScalePut(t, tx, ws, "projects", before.ID, peer)
				}
				reads := 0
				observed := WithSQLStatementObserver(ctx, func(sql string) {
					if strings.HasPrefix(sql, "SELECT ") && strings.Contains(sql, "SUBSTR(") && strings.Contains(sql, " FROM workspace_metadata_records ") {
						reads++
					}
				})
				handled, err = plan.writeLargeRow(observed, &fields, &fields.rows[0], 0)
				if !handled {
					t.Fatal("expected large write")
				}
				if mode == "reuse" && reads != 0 {
					t.Fatalf("reread locked large row in %d chunks", reads)
				}
			}
			if mode == "reuse" || mode == "first" {
				if err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				checkProjectChildRows(t, f, next)
				return
			}
			if !errors.Is(err, ErrConcurrentWrite) {
				t.Fatalf("expected conflict: %v", err)
			}
			if err := tx.Commit(); !errors.Is(err, ErrConcurrentWrite) {
				t.Fatalf("unexpected commit: %v", err)
			}
			if scaleHead(t, f) != head {
				t.Fatal("journal advanced on conflict")
			}
			if survivor != nil {
				checkProjectChildRows(t, f, *survivor)
				var raw []byte
				if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, before.ID).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var parent domain.Project
				if err := json.Unmarshal(raw, &parent); err != nil || !reflect.DeepEqual(parent, *survivor) {
					t.Fatalf("parent was replaced: %v", err)
				}
			}
		})
	}
}

// A legacy row can contain null even though the loaded project exposes [].
// Exercise the normal planner and row dispatch, including the slow recheck
// after another statement has invalidated any proof from rebase.
func TestProjectSplitLargeLegacyPinnedTeams(t *testing.T) {
	for _, mode := range []string{"normalized", "recheck", "changed-team", "changed-comment"} {
		t.Run(mode, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ctx, ws := t.Context(), f.data.Workspace.URLKey
			enableProjectSplitWrites(t, f)
			legacy := domain.Project{
				ID: "large-resource", Description: strings.Repeat("x", largeRowNodeCost+1),
				Resources: []domain.ProjectResource{{ID: "link", ProjectID: "large-resource", Title: "keep"}},
				Comments:  []domain.Comment{{ID: "base"}},
			}
			put := func(tx *sqlTx, value domain.Project) {
				t.Helper()
				if err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", value.ID}, splitWriteRecord(t, value), nil); err != nil {
					t.Fatal(err)
				}
			}
			seed := projectSplitTx(t, f)
			put(seed, legacy)
			if err := seed.Commit(); err != nil {
				t.Fatal(err)
			}
			read := func() domain.Project {
				t.Helper()
				var raw []byte
				if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, legacy.ID).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var project domain.Project
				if err := json.Unmarshal(raw, &project); err != nil {
					t.Fatal(err)
				}
				return project
			}
			before := cloneBootstrap(f.data)
			before.Projects = []domain.Project{read()}
			if !reflect.DeepEqual(before.Projects[0], legacy) {
				t.Fatal("legacy SQL row did not retain null pinnedTeamIds")
			}
			normalize(&before)
			if before.Projects[0].Resources[0].PinnedTeamIDs == nil {
				t.Fatal("load did not normalize pinnedTeamIds")
			}
			next := cloneBootstrap(before)
			next.Projects[0].Summary = "new summary"
			next.Projects[0].Comments = append(next.Projects[0].Comments, domain.Comment{ID: "new"})
			capture := func(data domain.Bootstrap) *metadataLogicalSource {
				t.Helper()
				source, err := captureMetadataLogicalSource(ctx, data, copyStamp{workspaceID: data.Workspace.ID})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(source.Release)
				return source
			}
			left, right := capture(before), capture(next)
			frames, err := newMetadataLogicalBuilder(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer frames.Close()
			for _, source := range []*metadataLogicalSource{left, right} {
				for _, storage := range source.stores {
					if err := frames.inheritLocations(storage); err != nil {
						t.Fatal(err)
					}
				}
			}
			owner := &ResourceRead{store: f.SQLiteStore}
			defer owner.Close()
			head := scaleHead(t, f)
			tx := projectSplitTx(t, f)
			plan := legacyMetadataWritePlan{store: f.SQLiteStore, tx: tx, workspace: ws, workspaceID: before.Workspace.ID, work: owner, frames: frames, requested: right, actual: right}
			field, ok := metadataFieldByName("projects")
			if !ok {
				t.Fatal("missing projects field")
			}
			selected := &legacyMetadataWriteField{field: field, before: left.fields[field.index], next: right.fields[field.index]}
			if err := plan.headers(ctx, selected); err != nil {
				t.Fatal(err)
			}
			if selected.full || len(selected.rows) != 1 || !selected.rows[0].changed || !largeRowSelected(selected.rows[0].before, selected.rows[0].next) {
				t.Fatal("expected one changed large row")
			}
			if err := plan.rebase(ctx, selected); err != nil {
				t.Fatal(err)
			}
			if ready, err := plan.arrayFastReady(ctx, selected); err != nil || !ready {
				t.Fatalf("array dispatch: %t %v", ready, err)
			}
			// The parent lock excludes outside writers. A later statement of
			// this same transaction can still change the checked row.
			switch mode {
			case "recheck":
				put(tx, domain.Project{ID: "unrelated"})
			case "changed-team", "changed-comment":
				peer := cloneBootstrap(before).Projects[0]
				peer.Resources[0].PinnedTeamIDs = nil
				if mode == "changed-team" {
					peer.Resources[0].PinnedTeamIDs = []string{"different-team"}
				} else {
					peer.Comments[0].Body = "concurrent edit"
				}
				put(tx, peer)
			}
			reads := 0
			observe := WithSQLStatementObserver(ctx, func(q string) {
				if strings.HasPrefix(q, "SELECT SUBSTR(") && strings.Contains(q, " FROM workspace_metadata_records ") {
					reads++
				}
			})
			err = plan.writeArray(observe, selected)
			if mode == "normalized" && reads != 0 {
				t.Fatalf("normalized project reread in %d chunks", reads)
			}
			if mode == "recheck" && reads == 0 {
				t.Fatal("unrelated write did not invalidate the proof")
			}
			want := next.Projects[0]
			if mode == "changed-team" || mode == "changed-comment" {
				if !errors.Is(err, ErrConcurrentWrite) {
					t.Fatalf("real change accepted: %v", err)
				}
				if err := tx.Commit(); !errors.Is(err, ErrConcurrentWrite) {
					t.Fatalf("conflict committed: %v", err)
				}
				if scaleHead(t, f) != head {
					t.Fatal("journal advanced on conflict")
				}
				want = legacy
			} else {
				if err != nil {
					t.Fatalf("normalization-only difference blocked update: %v", err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			if !reflect.DeepEqual(read(), want) {
				t.Fatal("unexpected stored project after write")
			}
			checkProjectChildRows(t, f, want)
		})
	}
}
