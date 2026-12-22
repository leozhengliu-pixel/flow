package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// The workspace loader can prewarm user lookups while preparing document
// indexes. Exercise the installed detail with and without those optional
// memos. A miss must not turn a two-person lookup into a directory walk.
func TestProjectDetailDisplayWork(t *testing.T) {
	// Vary just one collection at a time. Keep the original user subtests
	// and compare the last project with one or 255 unrelated predecessors.
	run := func(t *testing.T, dimension string, base map[string]MetadataReadCounts, n, projectCount int) {
		t.Helper()
		f := journalScaleDatabase(t)
		ws, owner, team := f.data.Workspace.URLKey, f.data.Viewer, f.data.Teams[0].ID
		const id = "d3-detail-work"
		lead := domain.User{ID: "d3-lead", DisplayName: "D3 lead", Active: true}
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "detail user index fixture"), ws, "test.detail_users", "", nil, func(d *domain.Bootstrap) error {
			for i := 0; i < n; i++ {
				d.Users = append(d.Users, domain.User{ID: fmt.Sprintf("unrelated-%04d", i), DisplayName: "other", Active: true})
			}
			d.Users = append(d.Users, lead)
			if projectCount != 0 {
				d.Projects = make([]domain.Project, 0, projectCount)
				for i := 1; i < projectCount; i++ {
					other := fmt.Sprintf("d3-other-%04d", i)
					d.Projects = append(d.Projects, domain.Project{ID: other, Name: other, TeamIDs: []string{team}, Status: d.ProjectStatuses[0]})
				}
			}
			d.Projects = append(d.Projects, domain.Project{ID: id, Name: id, Lead: &lead, Creator: &owner, CreatorID: owner.ID, TeamIDs: []string{team}, Status: d.ProjectStatuses[0]})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		view := documentPointView(t, f)
		f.db.SetMaxOpenConns(1)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		src, err := view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		defer src.Release()
		u, _, _ := metadataLogicalField("users")
		p, _, _ := metadataLogicalField("projects")
		frame := src.fields[u]
		userMemo, found := frame.source.userIndex(frame)
		projects := src.fields[p].documentProjectIndex()
		if projectCount != 0 {
			if projects == nil || len(projects.rows) != projectCount || projects.rows[projectCount-1].id != id {
				t.Fatal("require an indexed project collection with the target last")
			}
		}
		t.Logf("loaded: user memo=%t complete=%t project index=%t", found, userMemo.complete, projects != nil)
		// Evict only acceleration data, leaving immutable frames and SQL intact.
		reset := func(mode string) {
			if projects != nil {
				projects.display.Store(nil)
			}
			s := frame.source
			s.pendingMu.Lock()
			s.memoMu.Lock()
			for _, key := range s.userRanges.drop(frame.offset, frame.offset+frame.size, nil) {
				delete(s.userIndexes, key)
			}
			s.memoMu.Unlock()
			s.pendingMu.Unlock()
			switch mode {
			case "incomplete":
				// Same memo as the one recorded when the frame exceeds the ID cap.
				s.storeUserIndex(frame, metadataLogicalUserIndex{typ: frame.typ, size: frame.size})
			case "warm":
				if _, ok, err := metadataAggregateUserIndexOf(ctx, frame); err != nil || !ok {
					t.Fatalf("warm index: %v", err)
				}
			}
		}
		measure := func(mode string) MetadataReadCounts {
			t.Helper()
			reset(mode)
			userSQL, allSQL := 0, 0
			observed := WithSQLStatementObserver(ctx, func(q string) {
				allSQL++
				if strings.Contains(q, "workspace_metadata_records") && strings.Contains(q, "field='users'") {
					userSQL++
				}
			})
			counting := metadataLogicalSpoolCounting.Swap(true)
			defer metadataLogicalSpoolCounting.Store(counting)
			counts := CountMetadataReadsForTesting()
			before := counts()
			read, access, err := view.PreparePointProjectRead(observed, ws, owner.ID, nil, id)
			if err != nil {
				t.Fatal(err)
			}
			after := counts()
			defer read.Close()
			if err := view.ValidateAccess(ctx, access); err != nil {
				t.Fatal(err)
			}
			if !read.Allowed || len(read.Data.Projects) != 1 {
				t.Fatal("missing authorized project")
			}
			got := read.Data.Projects[0]
			if got.ID != id || got.Lead == nil || got.Lead.ID != lead.ID || got.Lead.DisplayName != lead.DisplayName || got.Creator == nil || got.Creator.ID != owner.ID || got.Creator.DisplayName != owner.DisplayName {
				t.Fatal("incorrect detail references")
			}
			index, ok := frame.source.userIndex(frame)
			delta := MetadataReadCounts{SpoolReads: after.SpoolReads - before.SpoolReads, SpoolBytes: after.SpoolBytes - before.SpoolBytes, DecodedBytes: after.DecodedBytes - before.DecodedBytes}
			t.Logf("%s: reads=%+v users SQL=%d total SQL=%d index=%t complete=%t", mode, delta, userSQL, allSQL, ok, index.complete)
			if mode == "cold" && ok || mode == "incomplete" && (!ok || index.complete) {
				t.Errorf("detail built a user index on %s lookup", mode)
			}
			if mode == "warm" && userSQL != 0 || mode != "warm" && userSQL != 2 {
				t.Errorf("%s: got %d user statements, want one batch for a miss and no SQL for a hit", mode, userSQL)
			}
			return delta
		}
		for _, mode := range []string{"cold", "incomplete", "warm"} {
			sample := measure(mode)
			if low, ok := base[mode]; ok {
				// Only the number of unrelated rows changes. Allow some
				// variation for generated IDs and offsets, never per-row work.
				if sample.SpoolReads > low.SpoolReads+64 || sample.SpoolBytes > low.SpoolBytes+4096 {
					t.Errorf("%s: %s growth changed detail cost: %+v -> %+v", mode, dimension, low, sample)
				}
			} else {
				base[mode] = sample
			}
		}
		if used := view.MetadataWorkUsedForTesting(); used != 0 {
			t.Errorf("retained work=%d", used)
		}

	}
	users, projects := map[string]MetadataReadCounts{}, map[string]MetadataReadCounts{}
	for _, n := range []int{2, 256} {
		t.Run(fmt.Sprint(n), func(t *testing.T) { run(t, "directory", users, n, 0) })
	}
	for _, n := range []int{2, 256} {
		t.Run(fmt.Sprintf("projects/%d", n), func(t *testing.T) { run(t, "project", projects, 2, n) })
	}
}
