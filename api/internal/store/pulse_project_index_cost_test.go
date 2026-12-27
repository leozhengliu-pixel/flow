package store

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"flow/api/internal/domain"
)

func pulseProjectIndexFixture(t *testing.T, projects []domain.Project, indexed bool) *PulseRead {
	t.Helper()
	source, err := captureMetadataLogicalSource(t.Context(), domain.Bootstrap{Projects: projects}, copyStamp{workspaceID: "pulse-projects", revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	r := &PulseRead{Snapshot: &PulseFeedSnapshot{}, source: source, store: &SQLiteStore{}}
	t.Cleanup(r.Close)
	if indexed {
		if index, err := buildDocumentProjectIndex(t.Context(), source, nil, nil, false); err != nil || index == nil {
			t.Fatalf("building project index: %v", err)
		}
	}
	if (r.field("projects").documentProjectIndex() != nil) != indexed {
		t.Fatalf("expected indexed=%t", indexed)
	}
	return r
}

func TestPulseProjectIndexRoot(t *testing.T) {
	projects := []domain.Project{
		{ID: "duplicate", Name: "first"},
		{ID: "duplicate", Name: "last"},
		{ID: "other", SlugID: "duplicate", Name: "slug collision"},
		{ID: "named", SlugID: "alias", PreviousSlugIDs: []string{"previous"}, Name: "unique"},
		{ID: "", Name: "empty"},
	}
	for _, indexed := range []bool{false, true} {
		t.Run(fmt.Sprintf("indexed=%t", indexed), func(t *testing.T) {
			r := pulseProjectIndexFixture(t, projects, indexed)
			for _, tc := range []struct{ id, name string }{
				{"duplicate", "last"}, {"named", "unique"}, {"", "empty"},
				{"missing", ""}, {"alias", ""}, {"previous", ""},
			} {
				start := len(r.Snapshot.Projects)
				if err := r.LoadSourceRoot(t.Context(), "project", tc.id); err != nil {
					t.Fatalf("load %q: %v", tc.id, err)
				}
				rows := r.Snapshot.Projects[start:]
				if tc.name == "" {
					if len(rows) != 0 {
						t.Fatalf("unexpected match for %q", tc.id)
					}
				} else if len(rows) != 1 || rows[0].ID != tc.id || rows[0].Name != tc.name {
					t.Fatalf("want one %q named %q, got %+v", tc.id, tc.name, rows)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			for _, id := range []string{"named", "missing"} {
				if err := r.LoadSourceRoot(ctx, "project", id); !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled lookup %q: %v", id, err)
				}
			}
			if !indexed && r.field("projects").documentProjectIndex() != nil {
				t.Fatal("a point read built a collection index")
			}
		})
	}
}

func TestPulseProjectIndexRootReads(t *testing.T) {
	old := metadataLogicalSpoolCounting.Swap(true)
	defer metadataLogicalSpoolCounting.Store(old)

	// Simulate two passes of 33 independent source builds, one more
	// than the server's source cache holds. Exclude index construction.
	const targets = 33
	measure := func(unrelated int) (hits, misses int64) {
		t.Helper()
		var projects []domain.Project
		for i := range unrelated {
			projects = append(projects, domain.Project{ID: fmt.Sprintf("other-%04d", i)})
		}
		selected := make([]string, targets)
		for i := range selected {
			selected[i] = fmt.Sprintf("target-%02d", i)
			projects = append(projects, domain.Project{ID: selected[i]})
		}
		r := pulseProjectIndexFixture(t, projects, true)
		defer r.Close()
		start := metadataLogicalSpoolReadCalls.Load()
		for range 2 {
			for _, id := range selected {
				if err := r.LoadSourceRoot(t.Context(), "project", id); err != nil {
					t.Fatal(err)
				}
			}
		}
		hits = metadataLogicalSpoolReadCalls.Load() - start
		start = metadataLogicalSpoolReadCalls.Load()
		if err := r.LoadSourceRoot(t.Context(), "project", "missing"); err != nil {
			t.Fatal(err)
		}
		misses = metadataLogicalSpoolReadCalls.Load() - start
		if len(r.Snapshot.Projects) != 2*targets {
			t.Fatalf("unexpected project count %d", len(r.Snapshot.Projects))
		}
		for i, row := range r.Snapshot.Projects {
			if row.ID != selected[i%targets] {
				t.Fatalf("project %d got %q", i, row.ID)
			}
		}
		t.Logf("unrelated=%d spool reads for %d hits=%d one miss=%d", unrelated, 2*targets, hits, misses)
		return hits, misses
	}
	smallHits, smallMiss := measure(1)
	largeHits, largeMiss := measure(1000)
	// Allow one extra frame read per lookup for layout differences.
	if largeHits > smallHits+2*targets || largeMiss > smallMiss+1 {
		t.Errorf("project lookup scanned unrelated rows: hits %d -> %d, miss %d -> %d", smallHits, largeHits, smallMiss, largeMiss)
	}
}

func TestPulseCommentFirstMatch(t *testing.T) {
	first := domain.Comment{ID: "match", User: domain.User{ID: "first"}}
	last := domain.Comment{ID: "match", User: domain.User{ID: "last"}}
	for _, byUpdate := range []bool{false, true} {
		data := domain.Bootstrap{ProjectUpdates: map[string][]domain.ProjectUpdate{"project": {
			{ID: "update", Comments: []domain.Comment{first, last}},
			{ID: "other", Comments: []domain.Comment{last}},
		}}}
		update, comment := "", first.ID
		if byUpdate {
			update, comment = "update", ""
			data.ProjectUpdates["project"][1].ID = update
		}
		source, err := captureMetadataLogicalSource(t.Context(), data, copyStamp{workspaceID: "pulse-comments", revision: 1})
		if err != nil {
			t.Fatal(err)
		}
		r := &PulseRead{Snapshot: &PulseFeedSnapshot{}, source: source, store: &SQLiteStore{}}
		t.Cleanup(r.Close)
		if err := r.LoadCommentTargets(t.Context(), update, comment); err != nil {
			t.Fatal(err)
		}
		got := r.Snapshot.ProjectUpdates["project"]
		if len(got) != 1 || got[0].ID != "update" {
			t.Fatalf("by update %t: expected the first update only", byUpdate)
		}
		// Selecting an update reserves its parent key and its ID once each.
		if byUpdate && len(r.releases) != 2 {
			t.Fatalf("update lookup reserved %d values, want 2", len(r.releases))
		}
		if !byUpdate && (len(got[0].Comments) != 1 || got[0].Comments[0].User.ID != first.User.ID) {
			t.Fatal("expected only the first matching comment")
		}
	}
}

func TestPulseCommentReleasesOtherInitiatives(t *testing.T) {
	var held, heldBytes [2]int
	for i, others := range []int{0, 20} {
		data := domain.Bootstrap{}
		for n := range others {
			data.Initiatives = append(data.Initiatives, domain.Initiative{ID: fmt.Sprint("other-", n), Name: "Other", Comments: []domain.Comment{{ID: fmt.Sprint("comment-", n)}}})
		}
		data.Initiatives = append(data.Initiatives, domain.Initiative{ID: "target", Name: "Target", Comments: []domain.Comment{{ID: "match"}}})
		source, err := captureMetadataLogicalSource(t.Context(), data, copyStamp{workspaceID: "pulse-comments", revision: 1})
		if err != nil {
			t.Fatal(err)
		}
		repo := &SQLiteStore{metadataResidency: newMetadataResidency()}
		r := &PulseRead{Snapshot: &PulseFeedSnapshot{}, source: source, store: repo}
		t.Cleanup(r.Close)
		if err := r.LoadCommentTargets(t.Context(), "", "match"); err != nil {
			t.Fatal(err)
		}
		if len(r.Snapshot.Initiatives) != 1 || r.Snapshot.Initiatives[0].ID != "target" {
			t.Fatalf("selected %d initiatives", len(r.Snapshot.Initiatives))
		}
		held[i] = len(r.releases)
		heldBytes[i] = repo.MetadataWorkUsedForTesting()
		r.Close()
		if remaining := repo.MetadataWorkUsedForTesting(); remaining != 0 {
			t.Fatalf("comment lookup retained %d bytes after close", remaining)
		}
	}
	if held[0] != held[1] || heldBytes[0] == 0 || heldBytes[0] != heldBytes[1] {
		t.Fatalf("reservations and bytes with other initiatives=%d/%d, without=%d/%d", held[1], heldBytes[1], held[0], heldBytes[0])
	}
}
