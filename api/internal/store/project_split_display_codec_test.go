package store

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectSplitDisplayPhysical(t *testing.T) {
	ctx := t.Context()
	const user = `member-<>&"中`
	for _, refs := range []projectSplitDisplayRefs{
		{leadID: user}, {creatorID: user, creator: true}, {creatorID: user, explicitID: true}, {leadID: user, creatorID: user, creator: true, explicitID: true},
	} {
		for _, mask := range []byte{0, 63} {
			m := projectSplitCompactMarker{mask: mask, serial: 22}
			fields, err := refs.encode(m)
			if err != nil {
				t.Fatal(err)
			}
			const prefix = `{"id":"p","teamIds":[],"position":-0,"summary":"\u003c",`
			raw := prefix + string(fields[1:])
			index, err := projectSplitCompactHeader(ctx, projectSplitExactTestPart(raw), "p", projectSplitComplete)
			if err != nil || index.display == nil || *index.display != refs || index.marker.mask != mask || index.marker.serial != 22 {
				t.Fatalf("display index mismatch: %v", err)
			}
			size, err := index.compactBytes(index.marker)
			if err != nil || size != len(raw) {
				t.Fatalf("size %d expected %d: %v", size, len(raw), err)
			}
			w := projectSplitCompactWriter{ctx: ctx}
			var out bytes.Buffer
			w.out = &out
			if err := w.compact(index, index.marker); err != nil || out.String() != raw {
				t.Fatalf("rewritten bytes: %v", err)
			}
			marker := index.marker
			marker.mask ^= 63
			marker.serial++
			wire, err := marker.wire()
			if err != nil || len(wire) != 47 {
				t.Fatal("marker width")
			}
			got, err := parseProjectSplitCompactMarker(projectSplitExactTestPart(wire))
			if err != nil || got != marker {
				t.Fatal("lost role bits")
			}
			for _, bad := range []string{
				prefix + `"lead":null,` + string(fields[1:]),
				prefix + `"creator":{},` + string(fields[1:]),
				prefix + `"leadId":"",` + string(fields[1:]),
				prefix + `"creatorId":"extra",` + string(fields[1:]),
				strings.Replace(raw, `\u003c\u003e`, "<>", 1),
				strings.Replace(raw, "v2:", "v1:", 1),
			} {
				if _, err := projectSplitCompactHeader(ctx, projectSplitExactTestPart(bad), "p", projectSplitCompact); err == nil {
					t.Fatalf("accepted invalid wire %s", bad)
				}
			}
		}
	}
}

func TestProjectSplitDisplayRoundTrip(t *testing.T) {
	ctx := t.Context()
	user := domain.User{ID: "display-codec", DisplayName: "Alice", AppTeamIDs: []string{"one", "two"}}
	projects := []domain.Project{
		{ID: "a", Lead: &user, Creator: &user, Comments: []domain.Comment{{ID: "visible", Body: "live"}}},
		{ID: "b", CreatorID: user.ID},
		{ID: "c", Lead: &user, Creator: &user, CreatorID: user.ID},
		{ID: "d", Creator: &user},
		{ID: "e", Lead: &domain.User{ID: "retired", Name: "historical"}},
	}
	f := projectCompactFixture(t, projects...)
	w := f.data.Workspace
	put := func() {
		tx := projectSplitTx(t, f)
		journalScalePut(t, tx, w.URLKey, "users", user.ID, user)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	put()
	b, err := f.prepareProjectCompact(ctx, w.URLKey, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer b.owner.Close()
	if b.directory <= 0 {
		t.Fatal("no directory version")
	}
	user.DisplayName = "Carol"
	put()
	user.DisplayName = "Alice"
	put()
	// Exercise the directory check directly. The independent journal
	// head check may reject this same race before reaching that fence.
	probe := projectSplitTx(t, f)
	err = checkDisplayVersion(ctx, probe, w.URLKey, b.directory)
	probe.Rollback()
	if !errors.Is(err, errFieldVersionConflict) {
		t.Fatalf("accepted rename back to identical bytes: %v", err)
	}
	if err := f.applyProjectCompact(ctx, b); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("accepted stale directory: %v", err)
	}
	checkProjectCompactState(t, f, "")
	b.owner.Close()
	for _, p := range projects {
		splitDetailCompactOne(t, f)
		raw := projectCompactData(t, f, p.ID)
		index, err := projectSplitCompactHeader(ctx, projectSplitExactTestPart(string(raw)), p.ID, projectSplitComplete)
		if err != nil {
			t.Fatal(err)
		}
		if index.marker.v2 != (p.ID != "e") || (index.marker.v2 && (bytes.Contains(raw, []byte(`"lead":`)) || bytes.Contains(raw, []byte(`"creator":`)))) {
			t.Fatalf("wrong display encoding %s", p.ID)
		}
		got := expandedProgressFixture(t, f, p.ID)
		if !bytes.Equal(splitWriteRecord(t, p).data, splitWriteRecord(t, got).data) {
			t.Fatalf("changed logical project %s", p.ID)
		}
	}
	splitDetailCompactPhase(t, f, projectSplitComplete)
	user.DisplayName = "Carol"
	put()
	p := expandedProgressFixture(t, f, "a")
	if p.Lead == nil || p.Creator == nil || p.CreatorID != "" || p.Lead.DisplayName != "Carol" || p.Creator.DisplayName != "Carol" {
		t.Fatal("display not resolved from the current snapshot")
	}
	check := func() {
		tx := projectSplitTx(t, f)
		defer tx.Rollback()
		owner := &ResourceRead{store: f.SQLiteStore}
		defer owner.Close()
		d := &projectSplitDisplayRefs{leadID: user.ID, creatorID: user.ID, creator: true}
		result := domain.Project{CreatorID: "unchanged"}
		missing := &projectSplitDisplayRefs{leadID: user.ID, creator: true, creatorID: "missing"}
		if err := missing.restore(ctx, owner, tx, w.URLKey, &result); !errors.Is(err, errProjectSplitMismatch) ||
			result.Lead != nil || result.Creator != nil || result.CreatorID != "unchanged" {
			t.Fatalf("partial publication on missing creator: %v", err)
		}
		wrong := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{reader: tx, database: f.db, workspace: "other"})
		if err := d.restore(wrong, owner, tx, w.URLKey, &result); !errors.Is(err, ErrResourceAccessChanged) {
			t.Fatalf("crossed scope: %v", err)
		}
		if err := d.restore(ctx, owner, tx, w.URLKey, &result); err != nil {
			t.Fatal(err)
		}
		if result.CreatorID != "" || !reflect.DeepEqual(result.Lead, &user) || !reflect.DeepEqual(result.Creator, &user) {
			t.Fatal("wrong display")
		}
		result.Lead.AppTeamIDs[0] = "changed"
		if result.Creator.AppTeamIDs[0] != "one" {
			t.Fatal("shared role storage")
		}
	}
	check()
	old := projectCompactData(t, f, p.ID)
	tx := projectSplitTx(t, f)
	next := p
	next.ProgressHistory = []domain.ProjectProgressHistoryPoint{{Date: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Value: 3}}
	if err := runSplitProgressStream(t, ctx, f, tx, p, next, true); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	after := projectCompactData(t, f, p.ID)
	if len(after) != len(old) || bytes.Equal(after, old) || !bytes.Contains(after, []byte(`"v2:`)) {
		t.Fatal("progress changed display encoding")
	}
}
