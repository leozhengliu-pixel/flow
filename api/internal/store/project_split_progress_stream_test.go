package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func splitStreamParent(t *testing.T, f scaleFixture, id string) domain.Project {
	t.Helper()
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, f.data.Workspace.URLKey, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var p domain.Project
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func runSplitProgressStream(t *testing.T, ctx context.Context, f scaleFixture, tx *sqlTx, before, next domain.Project, dual bool) error {
	t.Helper()
	base := f.data
	base.Projects = []domain.Project{before}
	left, err := captureMetadataLogicalSource(ctx, base, copyStamp{workspaceID: base.Workspace.ID})
	if err != nil {
		t.Fatal(err)
	}
	defer left.Release()
	base.Projects = []domain.Project{next}
	right, err := captureMetadataLogicalSource(ctx, base, left.Stamp())
	if err != nil {
		t.Fatal(err)
	}
	defer right.Release()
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
	work := &ResourceRead{store: f.SQLiteStore}
	defer work.Close()
	plan := &legacyMetadataWritePlan{
		store: f.SQLiteStore, tx: tx, workspace: base.Workspace.URLKey, workspaceID: base.Workspace.ID,
		work: work, frames: frames, requested: right, actual: right, progress: projectProgressStreamProgress(before.ID),
	}
	field, _ := metadataFieldByName("projects")
	index, _, _ := metadataLogicalField("projects")
	selected := &legacyMetadataWriteField{field: field, before: left.fields[index], next: right.fields[index]}
	if err := plan.headers(ctx, selected); err != nil {
		t.Fatal(err)
	}
	if handled, err := plan.rebaseProjectProgressRow(ctx, selected, 0); !handled {
		t.Fatal("project rebase escaped the stream", err)
	} else if err != nil {
		return err
	}
	pre, ok := plan.progressPreimages[before.ID]
	if ok != dual || ok && (pre.history.window != nil || pre.history.source != frames.storage || pre.history.size > 64<<10) {
		t.Fatal("unexpected retained history frame")
	}
	// A progress rebuild replaces the original row object under the lock.
	row := selected.rows[0]
	handled, err := plan.writeProjectProgressRow(ctx, selected, &row, 0)
	if !handled || len(plan.progressPreimages) != 0 {
		t.Fatal("stream did not consume its preimage")
	}
	return err
}

func TestProjectSplitProgressStream(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	point := domain.ProjectProgressHistoryPoint{Date: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), ScopeCount: 1}
	for _, mode := range []string{"embedded", "direct", "staged", "staged-count", "staged-conflict", "count-only", "conflict"} {
		if mode == "direct" {
			enableProjectSplitWrites(t, f)
		}
		t.Run(mode, func(t *testing.T) {
			dual := mode != "embedded"
			p := domain.Project{ID: "progress-" + mode, Description: "text", IssueCount: 1, ProgressHistory: []domain.ProjectProgressHistoryPoint{point}}
			if mode == "embedded" || strings.HasPrefix(mode, "staged") {
				p.Description = strings.Repeat("x", legacyProjectDirectBytes+1)
			}
			if mode == "staged" {
				// The extra [] below forces a normalized rebase. This project
				// has no issues in the fixture, so its loaded count is zero.
				// A nonzero base would also simulate a concurrent count edit.
				p.IssueCount = 0
				p.ProgressHistory[0].ScopeCount = 0
			}
			stored := p
			raw := splitWriteRecord(t, p).data
			if mode == "staged" || mode == "staged-conflict" {
				// The loaded callback and the outgoing marshal both omit [].
				// Only the actual SQL preimage can match this existing row.
				stored.ScopeHistory = []domain.ProjectProgressHistoryPoint{}
				raw = append(raw[:len(raw)-1], []byte(`,"scopeHistory":[]}`)...)
			}
			seed := projectSplitTx(t, f)
			journalScalePut(t, seed, ws, "projects", p.ID, json.RawMessage(raw))
			mirror := stored
			if mode == "conflict" {
				mirror.ProgressHistory = nil
			}
			if dual {
				if err := f.writeProjectSplitProgress(ctx, seed, ws, nil, &mirror); err != nil {
					t.Fatal(err)
				}
			}
			if err := seed.Commit(); err != nil {
				t.Fatal(err)
			}
			next := p
			next.IssueCount++
			if mode != "count-only" {
				next.ProgressHistory = []domain.ProjectProgressHistoryPoint{{Date: point.Date, ScopeCount: next.IssueCount}}
				next.ProgressHistoryCompact = true
			}
			chunks, childSQL := 0, 0
			observed := WithSQLStatementObserver(ctx, func(q string) {
				q = strings.ToLower(strings.TrimSpace(q))
				if strings.Contains(q, "from workspace_metadata_records") {
					if strings.HasPrefix(q, "select substr(") {
						chunks++
					}
					if strings.HasPrefix(q, "select data from") {
						t.Error("reread complete project")
					}
				}
				if strings.Contains(q, "workspace_content_records") {
					childSQL++
				}
			})
			head := scaleHead(t, f)
			tx := projectSplitTx(t, f)
			err := runSplitProgressStream(t, observed, f, tx, p, next, dual)
			if mode == "staged-conflict" {
				// As in the full plan, a merge conflict aborts before any
				// persistence. The caller owns rollback at this boundary.
				keys, ok := conflictedMetadataKeys(err)
				if !ok || !errors.Is(err, ErrConcurrentWrite) || len(keys) != 1 || keys[0] != (metadataRecordKey{"projects", p.ID}) {
					t.Fatal("expected a count conflict on this project", err, keys)
				}
				if err := tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				if childSQL != 0 || scaleHead(t, f) != head || !reflect.DeepEqual(splitStreamParent(t, f, p.ID), stored) {
					t.Fatal("rebase conflict touched persisted state")
				}
				checkProjectSplitProgress(t, f, mirror)
				return
			}
			commit := tx.Commit()
			parent := splitStreamParent(t, f, p.ID)
			if mode == "conflict" {
				if !errors.Is(err, ErrConcurrentWrite) || !errors.Is(commit, ErrConcurrentWrite) || parent.IssueCount != p.IssueCount {
					t.Fatal("stream conflict committed parent", err, commit, parent.IssueCount)
				}
				checkProjectSplitProgress(t, f, mirror)
				return
			}
			if err != nil || commit != nil {
				t.Fatal(err, commit)
			}
			if parent.IssueCount != next.IssueCount || parent.Description != p.Description || parent.ScopeHistory != nil || !sameProjectProgressHistories(parent, next) {
				t.Fatal("unexpected persisted project")
			}
			wantChunks := 0
			if len(raw) > legacyProjectDirectBytes {
				wantChunks = canonicalMetadataReadQueries(int64(len(raw)))
				if dual && f.dialect == "mysql" {
					wantChunks = 1
				}
			}
			if chunks != wantChunks {
				t.Fatalf("description reads %d want %d", chunks, wantChunks)
			}
			if (!dual || mode == "count-only") && childSQL != 0 {
				t.Fatalf("unexpected history SQL: %d", childSQL)
			}
			if dual {
				checkProjectSplitProgress(t, f, parent)
			}
		})
	}
}

func TestProjectSplitProgressMaintenance(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	enableProjectSplitWrites(t, f)
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, id := range []string{"maintenance", "conflict"} {
		p := domain.Project{ID: id, Description: "retained"}
		for n := range 4 {
			p.ProgressHistory = append(p.ProgressHistory, domain.ProjectProgressHistoryPoint{Date: start.AddDate(0, 0, 7*n), ScopeCount: 1})
		}
		raw := splitWriteRecord(t, p).data
		raw = append(raw[:len(raw)-1], []byte(`,"scopeHistory":[]}`)...)
		seed := projectSplitTx(t, f)
		journalScalePut(t, seed, ws, "projects", id, json.RawMessage(raw))
		mirror := p
		if id == "maintenance" {
			mirror.ScopeHistory = []domain.ProjectProgressHistoryPoint{}
		}
		if err := f.writeProjectSplitProgress(ctx, seed, ws, nil, &mirror); err != nil {
			t.Fatal(err)
		}
		if err := seed.Commit(); err != nil {
			t.Fatal(err)
		}
		record := projectProgressRecord{ws, id}
		changed, err := f.rewriteProjectProgress(ctx, record, false)
		parent := splitStreamParent(t, f, id)
		if id == "conflict" {
			if !errors.Is(err, ErrConcurrentWrite) || changed || parent.ProgressHistoryCompact || parent.ScopeHistory == nil {
				t.Fatal("maintenance conflict committed parent", changed, err)
			}
			checkProjectSplitProgress(t, f, mirror)
			continue
		}
		if err != nil || !changed || !parent.ProgressHistoryCompact || parent.ScopeHistory != nil || parent.Description != p.Description {
			t.Fatal("compact", changed, err)
		}
		checkProjectSplitProgress(t, f, parent)
		if changed, err = f.rewriteProjectProgress(ctx, record, false); err != nil || changed {
			t.Fatal("resume", changed, err)
		}
		if changed, err = f.rewriteProjectProgress(ctx, record, true); err != nil || !changed {
			t.Fatal("unpack", changed, err)
		}
		parent = splitStreamParent(t, f, id)
		if parent.ProgressHistoryCompact || len(parent.ProgressHistory) != 4 || len(parent.ScopeHistory) != 4 {
			t.Fatal("invalid unpacked series")
		}
		checkProjectSplitProgress(t, f, parent)
	}
}
