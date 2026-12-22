package store

import (
	"encoding/json"
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

func displayReceiptInput(t *testing.T) (domain.Bootstrap, domain.Bootstrap, []metadataRecordChange) {
	t.Helper()
	user := domain.User{ID: "receipt-actor", Active: true, DisplayName: "before", Email: "private@example.test"}
	ref := domain.User{ID: user.ID, DisplayName: user.DisplayName, Name: "embedded"}
	project := domain.Project{ID: "receipt-project", Name: "Project", Lead: &ref, Creator: &ref, CreatorID: ref.ID, Summary: "before"}
	before := domain.Bootstrap{Users: []domain.User{user}, Projects: []domain.Project{project}}
	user.DisplayName = "after"
	project.Summary = "after"
	next := domain.Bootstrap{Users: []domain.User{user}, Projects: []domain.Project{project}}
	changes, _, err := scaleRecordChanges(t.Context(), nil, before, next)
	if err != nil || len(changes) != 2 {
		t.Fatalf("display delta count=%d error=%v", len(changes), err)
	}
	if changes[0].field == "users" {
		changes[0], changes[1] = changes[1], changes[0]
	}
	if changes[0].field != "projects" || changes[1].field != "users" {
		t.Fatal("expected a project and a directory update")
	}
	return before, next, changes
}

// Use real SQL postimages for both halves of the change. The row visible to
// rebase can differ from, or be missing since, the callback preimage.
// No receipt is published here. Each transaction is rolled back.
func TestProjectDisplayReceiptRebase(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	for _, tc := range []struct{ name, skip, merge string }{
		{"direct", "", ""},
		{"project-absent", "projects", ""},
		{"user-absent", "users", ""},
		{"project-changed", "", "projects"},
		{"user-changed", "", "users"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			before, next, changes := displayReceiptInput(t)
			tx, err := f.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			p, u := before.Projects[0], before.Users[0]
			if tc.merge == "projects" {
				p.Lead = &domain.User{ID: "another-lead"}
			}
			if tc.merge == "users" {
				u.JobTitle = "peer"
			}
			if tc.skip != "" {
				if err := ensureOAuthMetadataShape(ctx, tx, ws, tc.skip, "array", ""); err != nil {
					t.Fatal(err)
				}
			}
			if tc.skip != "projects" {
				journalScalePut(t, tx, ws, "projects", p.ID, p)
			}
			if tc.skip != "users" {
				journalScalePut(t, tx, ws, "users", u.ID, u)
			}
			if err := scaleWriteChanges(ctx, tx, ws, newIssueReferences(next), changes); err != nil {
				t.Fatal(err)
			}
			for _, change := range changes {
				if change.skipped != (tc.skip == change.field) || change.merged != (tc.merge == change.field) {
					t.Fatalf("%s skipped=%t merged=%t", change.field, change.skipped, change.merged)
				}
			}
			got := scopedProjectDisplay(ws, p.ID, next.Users[0], &next, changes)
			if tc.skip != "" || tc.merge != "" {
				if got != (projectDisplayReceipt{}) {
					t.Error("indirect write produced a display receipt")
				}
				return
			}
			var raw []byte
			if err := tx.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='users' AND record_key=?", ws, u.ID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var stored domain.User
			if json.Unmarshal(raw, &stored) != nil || stored.DisplayName != "after" || stored.ID != u.ID || got.name != stored.DisplayName || got.actor != stored.ID || got.workspace != ws || got.project != p.ID || !got.lead || !got.creator {
				t.Fatal("receipt does not describe the written rows")
			}
		})
	}
}

func TestProjectDisplayReceiptFilter(t *testing.T) {
	for _, field := range []string{"projects", "users"} {
		for _, edit := range []struct {
			name  string
			apply func(*metadataRecordChange)
		}{
			{"insert", func(c *metadataRecordChange) { c.insert = true }},
			{"drop", func(c *metadataRecordChange) { c.drop = true }},
			{"empty", func(c *metadataRecordChange) { c.raw = nil }},
			{"foreign", func(c *metadataRecordChange) { c.key = "other" }},
		} {
			t.Run(field+"/"+edit.name, func(t *testing.T) {
				_, next, changes := displayReceiptInput(t)
				for i := range changes {
					if changes[i].field == field {
						edit.apply(&changes[i])
					}
				}
				if scopedProjectDisplay("ws", next.Projects[0].ID, next.Users[0], &next, changes) != (projectDisplayReceipt{}) {
					t.Error("unverified direct update produced a receipt")
				}
			})
		}
	}
	for _, tc := range []struct {
		name string
		edit func(*domain.User)
	}{
		{"inactive", func(u *domain.User) { u.Active = false }},
		{"app", func(u *domain.User) { u.App = true }},
		{"delegated", func(u *domain.User) { u.Via = &domain.ActorBot{} }},
		{"oauth", func(u *domain.User) { u.OAuthClientID = "app" }},
		{"nul", func(u *domain.User) { u.DisplayName = "new\x00name" }},
		{"invalid", func(u *domain.User) { u.DisplayName = "new\xffname" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, next, changes := displayReceiptInput(t)
			tc.edit(&next.Users[0])
			if scopedProjectDisplay("ws", next.Projects[0].ID, next.Users[0], &next, changes) != (projectDisplayReceipt{}) {
				t.Error("unverified actor produced a receipt")
			}
		})
	}
}

func TestProjectDisplayReceiptResponse(t *testing.T) {
	_, next, changes := displayReceiptInput(t)
	actor, p := next.Users[0], next.Projects[0]
	_, plan := WithPostCommitPlan(t.Context(), "project.updated")
	plan.projectDisplay = scopedProjectDisplay("ws", p.ID, actor, &next, changes)
	// The callback's pointers may be shared. The receipt must not retain them
	// or replace existing reference details with the directory user.
	next.Users[0].DisplayName = "later"
	for _, tc := range []struct{ ws, user, id string }{
		{"other", actor.ID, p.ID}, {"ws", "other", p.ID}, {"ws", actor.ID, "other"},
	} {
		response := p
		response.ID = tc.id
		plan.ApplyProjectDisplay(tc.ws, tc.user, &response)
		if response.Lead != p.Lead || response.Creator != p.Creator || p.Lead.DisplayName != "before" {
			t.Fatal("receipt crossed its request boundary")
		}
	}
	response := p
	plan.ApplyProjectDisplay("ws", actor.ID, &response)
	want := *p.Lead
	want.DisplayName = actor.DisplayName
	if response.Lead == response.Creator || response.Lead == p.Lead || response.Creator == p.Creator || !reflect.DeepEqual(response.Lead, &want) || !reflect.DeepEqual(response.Creator, &want) || p.Lead.DisplayName != "before" {
		t.Fatal("receipt did not isolate the two display references")
	}
	response.Lead.DisplayName = "local"
	if response.Creator.DisplayName != "after" || p.Lead.DisplayName != "before" {
		t.Fatal("one response changed another reference")
	}
	response = p
	response.Lead = &domain.User{ID: "other", DisplayName: "other"}
	response.Creator = nil
	plan.ApplyProjectDisplay("ws", actor.ID, &response)
	if response.Lead.DisplayName != "other" || response.Creator != nil {
		t.Fatal("receipt changed a different or absent reference")
	}
	next.Users[0] = actor
	next.Projects[0].Lead = &domain.User{ID: "other"}
	plan.projectDisplay = scopedProjectDisplay("ws", p.ID, actor, &next, changes)
	response = p
	plan.ApplyProjectDisplay("ws", actor.ID, &response)
	if response.Lead != p.Lead || response.Creator.DisplayName != "after" {
		t.Fatal("receipt projected an unconfirmed role")
	}
	plan.Add(PostCommitJob{Kind: PostCommitPrune})
	plan.Reset()
	response = p
	plan.ApplyProjectDisplay("ws", actor.ID, &response)
	if plan.projectDisplay != (projectDisplayReceipt{}) || len(plan.jobs) != 0 || plan.event != "project.updated" || response.Creator != p.Creator || response.Lead != p.Lead {
		t.Fatal("retry retained an earlier attempt")
	}
}
