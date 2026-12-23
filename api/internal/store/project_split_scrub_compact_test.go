package store

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func scrubCompactMarker(t *testing.T, raw []byte, id string) projectSplitCompactMarker {
	t.Helper()
	index, err := projectSplitCompactHeader(t.Context(), legacySessionJSONPart{input: bytes.NewReader(raw), size: int64(len(raw))}, id, projectSplitComplete)
	if err != nil {
		t.Fatal(err)
	}
	return index.marker
}

func TestProjectSplitScrubCompact(t *testing.T) {
	person := domain.User{ID: "scrub-member", Name: "private-name", DisplayName: "private-label", Email: "private@example.test"}
	deleted := domain.DeletedUserIdentity(person.ID)
	longID := strings.Repeat("m", 190)
	for _, phase := range []int{projectSplitCompact, projectSplitComplete} {
		name := "mixed"
		if phase == projectSplitComplete {
			name = "complete"
		}
		t.Run(name, func(t *testing.T) {
			// Only child rows in a and b contain the member. c has both an
			// embedded copy and a child. Unaffected d must not move.
			a := domain.Project{ID: "a", Comments: []domain.Comment{{ID: "one", Body: "keep", User: person}, {ID: "two", User: person}},
				DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "rev", ProjectID: "a", Author: person, Description: "old"}}}
			b := domain.Project{ID: "b", Milestones: []domain.ProjectMilestone{{ID: longID, ProjectID: "b", Name: "keep", DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "nested", ProjectID: "b", Author: person}}}}}
			c := domain.Project{ID: "c", Lead: &person, Comments: []domain.Comment{{ID: "also", User: person}}}
			d := domain.Project{ID: "d", Name: "untouched"}
			f := projectCompactFixture(t, a, b, c, d)
			ctx, w := t.Context(), f.data.Workspace
			splitDetailCompactOne(t, f)
			splitDetailCompactOne(t, f)
			if phase == projectSplitComplete {
				splitDetailCompactOne(t, f)
				splitDetailCompactOne(t, f)
				splitDetailCompactPhase(t, f, phase)
			}
			projects := []domain.Project{a, b, c, d}
			original := map[string][]byte{}
			version := func(id string) string {
				t.Helper()
				v, missing, err := f.RecordVersion(ctx, w.URLKey, RecordKey{Kind: "projects", ID: id})
				if err != nil || missing || v == "" {
					t.Fatalf("version %s missing %v: %v", id, missing, err)
				}
				return v
			}
			versions := map[string]string{}
			for _, p := range projects {
				original[p.ID] = projectCompactData(t, f, p.ID)
				versions[p.ID] = version(p.ID)
			}
			head := scaleHead(t, f)
			view := &SQLiteStore{db: f.db, dialect: f.dialect, metadataResidency: newMetadataResidency()}
			// Count only anonymized values. A marker-only update contains no PII.
			if n, err := view.scrubPersonCopiesBounded(ctx, w.URLKey, w.ID, deleted); err != nil || n != 6 {
				t.Fatalf("changed %d: %v", n, err)
			}
			if view.metadataResidency.work.used != 0 {
				t.Fatal("leaked scrub work")
			}
			for _, p := range projects {
				raw := projectCompactData(t, f, p.ID)
				if p.ID == "d" {
					if version(p.ID) != versions[p.ID] || !bytes.Equal(raw, original[p.ID]) {
						t.Fatal("unrelated project advanced")
					}
					continue
				}
				if version(p.ID) == versions[p.ID] {
					t.Fatalf("project %s not advanced", p.ID)
				}
				if p.ID != "c" || phase == projectSplitComplete {
					prior := scrubCompactMarker(t, original[p.ID], p.ID)
					want := prior
					want.serial++
					if got := scrubCompactMarker(t, raw, p.ID); got != want {
						t.Fatalf("marker %s got %+v want %+v", p.ID, got, want)
					}
					if p.ID != "c" {
						oldWire, _ := prior.wire()
						nextWire, _ := want.wire()
						if !bytes.Equal(raw, bytes.Replace(original[p.ID], []byte(oldWire), []byte(nextWire), 1)) {
							t.Fatalf("rewrote unrelated bytes of %s", p.ID)
						}
					}
				} else if bytes.Contains(raw, []byte(projectSplitCompactKey)) {
					t.Fatal("scrub compacted a legacy project")
				}
				var fingerprint string
				var n int
				if err := f.db.QueryRowContext(ctx, "SELECT version,body_bytes FROM metadata_catalog WHERE workspace_key=? AND field='projects' AND record_key=?", w.URLKey, p.ID).Scan(&fingerprint, &n); err != nil || fingerprint != metadataFingerprint(raw) || n != len(raw) {
					t.Fatalf("stale catalog for %s: %v", p.ID, err)
				}
			}
			a.Comments[0].User, a.Comments[1].User, a.DescriptionRevisions[0].Author = deleted, deleted, deleted
			b.Milestones[0].DescriptionRevisions[0].Author = deleted
			c.Lead, c.Comments[0].User = &deleted, deleted
			for _, want := range []domain.Project{a, b, c} {
				got := expandedProgressFixture(t, f, want.ID)
				if !bytes.Equal(splitWriteRecord(t, got).data, splitWriteRecord(t, want).data) {
					t.Fatalf("unexpected logical project %s", want.ID)
				}
			}
			page, err := f.ReadCommittedChanges(ctx, w.ID, head, 10, MetadataRecordPageMaxBytes)
			if err != nil || page.ResyncRequired || page.HasMore || len(page.Transactions) != 1 {
				t.Fatalf("expected one scrub transaction: %v", err)
			}
			changes := map[RecordKey]string{}
			for _, delta := range page.Transactions[0].Records {
				if delta.Deleted || changes[delta.Key] != "" {
					t.Fatal("expected one live delta per affected row")
				}
				changes[delta.Key] = delta.Version
			}
			for _, id := range []string{"a", "b", "c"} {
				if changes[RecordKey{Kind: "projects", ID: id}] != version(id) {
					t.Fatalf("missing project %s delta", id)
				}
			}
			if len(changes) != 8 || changes[projectMilestoneKey("b", longID)] == "" {
				t.Fatalf("expected 5 child and 3 parent deltas: %v", changes)
			}
			head = scaleHead(t, f)
			if n, err := view.scrubPersonCopiesBounded(ctx, w.URLKey, w.ID, deleted); err != nil || n != 0 || head != scaleHead(t, f) {
				t.Fatalf("repeat changed %d: %v", n, err)
			}
		})
	}
}

func TestProjectSplitScrubCompactRollback(t *testing.T) {
	person := domain.User{ID: "scrub-member", DisplayName: "private-label"}
	makeProject := func(id string) domain.Project {
		return domain.Project{ID: id, Comments: []domain.Comment{{ID: "one", User: person}}}
	}
	a, b := makeProject("a"), makeProject("b")
	f := projectCompactFixture(t, a, b)
	splitDetailCompactOne(t, f)
	splitDetailCompactOne(t, f)
	ctx, w := t.Context(), f.data.Workspace
	before := projectCompactData(t, f, a.ID)
	raw := projectCompactData(t, f, b.ID)
	marker := scrubCompactMarker(t, raw, b.ID)
	old, _ := marker.wire()
	marker.serial = ^uint64(0)
	next, _ := marker.wire()
	tx := projectSplitTx(t, f)
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key=?", bytes.Replace(raw, []byte(old), []byte(next), 1), w.URLKey, b.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	head := scaleHead(t, f)
	view := &SQLiteStore{db: f.db, dialect: f.dialect, metadataResidency: newMetadataResidency()}
	if n, err := view.scrubPersonCopiesBounded(ctx, w.URLKey, w.ID, domain.DeletedUserIdentity(person.ID)); n != 0 || !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("overflow changed %d: %v", n, err)
	}
	if view.metadataResidency.work.used != 0 || head != scaleHead(t, f) || !bytes.Equal(before, projectCompactData(t, f, a.ID)) {
		t.Fatal("partial scrub or leaked work")
	}
	checkProjectChildRows(t, f, a)
	checkProjectChildRows(t, f, b)
}
