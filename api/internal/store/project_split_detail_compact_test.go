package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// An isolated fixture can exercise shapes that the deployment API still
// refuses to enable. Keep every physical row change on the real codec.
func splitDetailCompactPhase(t *testing.T, f scaleFixture, phase int) {
	t.Helper()
	ctx, w := t.Context(), f.data.Workspace
	if _, err := f.db.ExecContext(ctx, "UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", phase, w.ID); err != nil {
		t.Fatal(err)
	}
	if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state.phase != phase {
		t.Fatalf("phase=%d: %v", state.phase, err)
	}
}

func splitDetailCompactOne(t *testing.T, f scaleFixture) {
	t.Helper()
	w := f.data.Workspace
	pass, err := f.runProjectCompactPass(t.Context(), w.URLKey, w.ID, 1, time.Second)
	if err != nil || pass.written != 1 {
		t.Fatalf("compaction %+v: %v", pass, err)
	}
}

func TestProjectSplitDetailCompactInstalled(t *testing.T) {
	f, _, p := splitDetailFixture(t)
	ctx, w := t.Context(), f.data.Workspace
	before := splitDetailHotView(t, f)
	enableSplitDetailForTest(t, f, p)
	want := map[string][]byte{}
	for _, path := range splitDetailPaths(before, f, p.SlugID) {
		want[path.name] = path.detail(t, before, p.ID, true)
	}
	assert := func(view *SQLiteStore) {
		t.Helper()
		for _, path := range splitDetailPaths(view, f, p.SlugID) {
			if got := path.detail(t, view, p.ID, true); !bytes.Equal(got, want[path.name]) {
				t.Fatalf("%s response changed", path.name)
			}
			if path.name == "trusted-installed" {
				continue
			}
			var seen splitDetailLookups
			denied := &domain.APIKey{ID: "limited", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{"other"}}
			blocked, _, err := path.read(seen.observe(ctx), denied)
			defer blocked.Close()
			if err != nil && !errors.Is(err, ErrAuthForbidden) || blocked != nil && (blocked.Allowed || len(blocked.Data.Projects) != 0) || seen != (splitDetailLookups{}) {
				t.Fatalf("%s denial fetched children %+v: %v", path.name, seen, err)
			}
		}
	}
	splitDetailCompactPhase(t, f, projectSplitCompact)
	assert(before)
	splitDetailCompactOne(t, f)
	// The old installation must never combine a header from one revision
	// and child rows from another.
	var seen splitDetailLookups
	if _, err := f.db.ExecContext(ctx, "INSERT INTO workspace_cache_revisions(workspace_key,kind,shard,revision) VALUES(?,?,0,1) ON CONFLICT(workspace_key,kind,shard) DO UPDATE SET revision=workspace_cache_revisions.revision+1", w.URLKey, cacheKindMetadata); err != nil {
		t.Fatal(err)
	}
	old, _, err := before.BeginInstalledResourcePointRead(seen.observe(ctx), w.URLKey, "projects", p.ID)
	defer old.Close()
	if old != nil || !errors.Is(err, ErrResourceAccessChanged) || seen != (splitDetailLookups{}) {
		t.Fatalf("mixed generation %+v: %v", seen, err)
	}
	view := splitDetailHotView(t, f)
	assert(view)
	splitDetailCompactPhase(t, f, projectSplitComplete)
	assert(view)
	tx := projectSplitTx(t, f)
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", w.URLKey, projectCommentKind, p.ID, p.Comments[1].ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, path := range splitDetailPaths(view, f, p.SlugID) {
		read, _, err := path.read(ctx, nil)
		defer read.Close()
		if read != nil || !errors.Is(err, errProjectChildRows) {
			t.Fatalf("%s missing tail: %v", path.name, err)
		}
	}
}

func TestProjectSplitDetailCompactWire(t *testing.T) {
	f, _, p := splitDetailFixture(t)
	ctx, w := t.Context(), f.data.Workspace
	enableSplitDetailForTest(t, f, p)
	splitDetailCompactPhase(t, f, projectSplitCompact)
	legacy := projectCompactData(t, f, p.ID)
	splitDetailCompactOne(t, f)
	compact := projectCompactData(t, f, p.ID)
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	snap := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: f.db, workspace: w.URLKey, reader: tx})
	view := scaleResidentProbe(f.SQLiteStore)
	defer view.releaseMetadataLogicalSources()
	check := func(raw []byte, phase int, want error) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?", raw, w.URLKey, "projects", p.ID); err != nil {
			t.Fatal(err)
		}
		read := &ResourceRead{store: view}
		var seen splitDetailLookups
		parent, shape, err := read.projectDetailParent(seen.observe(snap), tx, w.URLKey, p.ID, p, phase)
		read.Close()
		if !errors.Is(err, want) || seen != (splitDetailLookups{}) || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatalf("unexpected parent %+v, retained %d: %v", seen, view.MetadataWorkUsedForTesting(), err)
		}
		if want == nil && (parent.ID != p.ID || parent.Name != p.Name || parent.Comments != nil || parent.Milestones != nil || shape.comments != 2 || shape.revisions != 2 || shape.milestones != 2) {
			t.Fatalf("parent projection %+v", shape)
		}
	}
	check(legacy, projectSplitCompact, nil)
	check(legacy, projectSplitComplete, errProjectSplitMismatch)
	check(compact, projectSplitCompact, nil)
	check(compact, projectSplitComplete, nil)
	check(bytes.Replace(compact, []byte(`"v1:`), []byte(`"v2:`), 1), projectSplitCompact, errProjectSplitMismatch)
	for _, member := range []string{`"comments":[]`, `"scopeHistory":null`, `"name":"duplicate"`, `"_flowProjectSplit":null`, `"_flowProjectSpl\u0069t":null`} {
		raw := append(bytes.Clone(compact[:len(compact)-1]), []byte(","+member+"}")...)
		check(raw, projectSplitCompact, errProjectSplitMismatch)
	}
	view.metadataResidency.work.limit = 1 << 20
	check(compact, projectSplitComplete, ErrMetadataWorkBudget)
}

func TestProjectSplitDetailCompactWindow(t *testing.T) {
	bootstrapProjectionReadSetup(t)
	points := []domain.ProjectProgressHistoryPoint{{Date: time.Unix(86400, 0).UTC(), Value: 1}, {Date: time.Unix(172800, 0).UTC(), Value: 2}}
	p := domain.Project{ID: "progress", Name: "window", Description: strings.Repeat("x", MetadataRecordPageMaxBytes+1), ProgressHistory: points}
	f := projectCompactFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	request := func(ctx context.Context, key *domain.APIKey) (domain.ProjectProgressHistory, error) {
		t.Helper()
		result, err := f.BeginProjectProgressRead(ctx, w.URLKey, f.data.Viewer.ID, key, p.ID, ProjectProgressWindow{Limit: 1})
		if err != nil {
			return domain.ProjectProgressHistory{}, err
		}
		defer result.Close()
		return result.History, nil
	}
	want, err := request(ctx, nil)
	if err != nil || len(want.ProgressHistory) != 1 || want.ProgressHistory[0].Value != 2 || want.Before == "" {
		t.Fatalf("legacy page %+v: %v", want, err)
	}
	splitDetailCompactOne(t, f)
	for _, phase := range []int{projectSplitCompact, projectSplitComplete} {
		splitDetailCompactPhase(t, f, phase)
		var seen splitDetailLookups
		got, err := request(seen.observe(ctx), nil)
		if err != nil || seen != (splitDetailLookups{}) || !reflect.DeepEqual(got, want) {
			t.Fatalf("phase %d: page %+v, unrelated reads %+v: %v", phase, got, seen, err)
		}
	}
	observed := false
	track := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "FROM workspace_content_records") && strings.Contains(q, "resource_id") {
			observed = true
		}
	})
	denied := &domain.APIKey{ID: "limited", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{"other"}}
	if _, err := request(track, denied); !errors.Is(err, ErrAuthForbidden) || observed {
		t.Fatalf("denied progress, read=%t: %v", observed, err)
	}
	revoke := WithSQLStatementObserver(ctx, func(q string) {
		if !observed && strings.Contains(q, "FROM workspace_content_records") && strings.Contains(q, "resource_id") {
			observed = true
			if _, err := f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", w.ID); err != nil {
				t.Fatal(err)
			}
		}
	})
	if _, err := request(revoke, nil); !observed || !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("revoked history delivered, read=%t: %v", observed, err)
	}
}

func TestProjectSplitDetailCompactProgressMask(t *testing.T) {
	p := domain.Project{ID: "p", ProgressHistory: []domain.ProjectProgressHistoryPoint{}, ProgressHistoryCompact: true}
	raw, err := json.Marshal(projectSplitProgressImage(&p))
	if err != nil {
		t.Fatal(err)
	}
	for _, mask := range []uint8{0, 1 << 4, 1 << 5} {
		page := newProgressWindowPage(ProjectProgressWindow{Limit: 1})
		if err := page.readSplitProgressJSON(t.Context(), bytes.NewReader(raw), int64(len(raw)), p.ID, mask); !errors.Is(err, errProjectSplitProgress) {
			t.Fatalf("accepted mask %x: %v", mask, err)
		}
	}
}
