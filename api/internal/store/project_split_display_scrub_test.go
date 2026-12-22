package store

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitDisplayScrub(t *testing.T) {
	person := domain.User{ID: "display-scrub", Name: "private", DisplayName: "private", Active: true, EmailVerified: true, AppTeamIDs: []string{"one"}}
	deleted := domain.DeletedUserIdentity(person.ID)
	for _, inline := range []bool{false, true} {
		name := "row"
		if inline {
			name = "inline"
		}
		t.Run(name, func(t *testing.T) {
			a := domain.Project{ID: "a", Lead: &person, Creator: &person}
			b := domain.Project{ID: "b", Creator: &person, CreatorID: person.ID, Comments: []domain.Comment{{ID: "one", User: person}}}
			f := projectCompactFixture(t, a, b)
			ctx, w := t.Context(), f.data.Workspace
			tx := projectSplitTx(t, f)
			if inline {
				before := domain.Bootstrap{Workspace: w, Users: append([]domain.User(nil), f.data.Users...)}
				after := domain.Bootstrap{Workspace: w, Users: append(append([]domain.User(nil), before.Users...), person, person)}
				if _, err := f.writeWorkspaceMetadataDelta(ctx, tx, w.URLKey, before, &after); err != nil {
					t.Fatal(err)
				}
			} else {
				journalScalePut(t, tx, w.URLKey, "users", person.ID, person)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			splitDetailCompactOne(t, f)
			splitDetailCompactOne(t, f)
			splitDetailCompactPhase(t, f, projectSplitComplete)
			old := projectCompactData(t, f, a.ID)
			mark := scrubCompactMarker(t, projectCompactData(t, f, b.ID), b.ID)
			if !mark.v2 || !scrubCompactMarker(t, old, a.ID).v2 {
				t.Fatal("fixture needs v2 references")
			}
			view := &SQLiteStore{db: f.db, dialect: f.dialect, metadataResidency: newMetadataResidency()}
			if n, err := view.scrubPersonCopiesBounded(ctx, w.URLKey, w.ID, deleted); err != nil || n != 2 {
				t.Fatalf("expected one directory and one comment change, got %d: %v", n, err)
			}
			if !bytes.Equal(old, projectCompactData(t, f, a.ID)) {
				t.Fatal("erasing a directory entry changed an ID-only parent")
			}
			mark.serial++
			if got := scrubCompactMarker(t, projectCompactData(t, f, b.ID), b.ID); got != mark {
				t.Fatal("child change must advance only the serial")
			}
			for _, p := range []domain.Project{a, b} {
				got := expandedProgressFixture(t, f, p.ID)
				if !reflect.DeepEqual(got.Creator, &deleted) || got.CreatorID != p.CreatorID || (p.Lead == nil) != (got.Lead == nil) || got.Lead != nil && !reflect.DeepEqual(got.Lead, &deleted) {
					t.Fatalf("unexpected role after erasure for %s", p.ID)
				}
			}
			if inline {
				var raw []byte
				if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", w.URLKey).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var root struct{ Users []domain.User }
				if err := json.Unmarshal(raw, &root); err != nil || len(root.Users) < 2 || !reflect.DeepEqual(root.Users[len(root.Users)-2:], []domain.User{deleted, deleted}) {
					t.Fatal("not all directory copies erased")
				}
			}
			head := scaleHead(t, f)
			if n, err := view.scrubPersonCopiesBounded(ctx, w.URLKey, w.ID, deleted); err != nil || n != 0 || scaleHead(t, f) != head || view.metadataResidency.work.used != 0 {
				t.Fatalf("repeat changed %d or leaked work: %v", n, err)
			}
		})
	}
}

// A repeated generic scrub reports this directory entry as unchanged.
// The directory-specific repair must remain scoped to directory entries.
func TestProjectSplitDisplayScrubLegacy(t *testing.T) {
	anon := domain.DeletedUserIdentity("former")
	stale := anon
	stale.Active, stale.EmailVerified = true, true
	stale.AppTeamIDs = []string{"one", "two"}
	raw, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	if _, changed := ScrubPersonJSON(raw, anon, false); changed {
		t.Fatal("fixture must be unchanged by the legacy scrub")
	}
	d := newScrubDirectory(anon)
	for _, keys := range [][]string{{"users", "other"}, {"projects", anon.ID}, {"settings", anon.ID}} {
		if d.forRow("workspace_metadata_records", keys) != nil {
			t.Fatal("applied directory rules to another record")
		}
	}
	apply := d.forRow("workspace_metadata_records", []string{"users", anon.ID})
	next, changed := scrubPersonJSON(raw, anon, false, apply)
	var got domain.User
	if !changed || json.Unmarshal(next, &got) != nil || !reflect.DeepEqual(got, anon) {
		t.Fatal("legacy directory entry not repaired")
	}
	if _, changed := scrubPersonJSON(next, anon, false, apply); changed {
		t.Fatal("directory repair was not idempotent")
	}
	other := domain.User{ID: "other", Active: true}
	root := map[string]any{"users": []domain.User{stale, other, stale}, "viewer": stale, "number": json.Number("9007199254740993")}
	raw, err = json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	next, changed = scrubPersonJSON(raw, anon, false, d.forRow("workspace_states", nil))
	var result struct {
		Users  []domain.User
		Viewer domain.User
		Number json.Number
	}
	if !changed || json.Unmarshal(next, &result) != nil || !reflect.DeepEqual(result.Users, []domain.User{anon, other, anon}) || !reflect.DeepEqual(result.Viewer, stale) || result.Number != "9007199254740993" {
		t.Fatal("inline repair changed a sibling or missed a duplicate")
	}
}
