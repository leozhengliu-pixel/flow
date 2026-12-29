package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

func TestIssueBatchFamilyPreferences(t *testing.T) {
	useProductionAggregateLookups(t)
	var muted, watching, done string
	f := seedReferenceRows(t, 8, 1, 3, referenceSeedOptions{
		seedWorkspace: func(d *domain.Bootstrap, viewer domain.User, ids []string) {
			i := slices.Index(ids, viewer.ID)
			muted, watching = ids[(i+1)%3], ids[(i+2)%3]
			team := d.Teams[0].ID
			settings := teamSettings(d, team)
			settings.AutoCloseSubIssues, settings.AutoCloseParents = true, true
			d.TeamSettings[team] = settings
			state := firstStateOfType(d, team, "completed")
			if state == nil {
				t.Fatal("missing completed state")
			}
			done = state.ID
			p := defaultPreferences(muted)
			p.Inbox.Categories["statusChanges"] = false
			if d.NotificationPreferences == nil {
				d.NotificationPreferences = map[string]domain.NotificationPreferences{}
			}
			d.NotificationPreferences[muted] = p
			p = defaultPreferences(watching)
			p.Email.Enabled = false
			p.Inbox.Enabled, p.Desktop.Enabled = true, true
			p.Inbox.Categories["statusChanges"], p.Desktop.Categories["statusChanges"] = true, true
			p.Chat = &domain.NotificationChannelPreferences{Enabled: true, Categories: map[string]bool{"statusChanges": true}}
			d.NotificationPreferences[watching] = p
			d.PushSubscriptions = append(d.PushSubscriptions, domain.PushSubscription{
				ID: "family-push", UserID: watching, Enabled: true, Endpoint: "https://example.test/push",
			})
		},
		editIssue: func(n int, issue *domain.Issue, _ []domain.User) {
			if n%2 == 0 {
				issue.SubIssueIDs = []string{referenceIssue(n + 1)}
			} else {
				parent := referenceIssue(n - 1)
				issue.ParentID = &parent
			}
			// Only the unselected relative has subscribers.
			if (n < 4) == (n%2 == 1) {
				issue.SubscriberIDs = []string{muted, watching}
			}
		},
	})
	ws := f.data.Workspace.URLKey
	update := domain.IssueUpdateInput{StateID: &done}
	edit := func(t *testing.T, target, relative string, batch bool) []string {
		t.Helper()
		method, path, input := http.MethodPatch, "/api/issue-records/"+target, any(update)
		if batch {
			method, path = http.MethodPost, rowAuthorizationPath
			input = domain.BatchIssueUpdateInput{IssueIDs: []string{target}, Update: update}
		}
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, f.request(t, method, path, input))
		if w.Code != http.StatusOK {
			t.Fatalf("%s HTTP %d", method, w.Code)
		}
		row, err := f.repository.IssueRecord(t.Context(), ws, relative)
		if err != nil || row.State.ID != done || row.Version != 2 {
			t.Fatalf("%s relative state=%s version=%d err=%v", method, row.State.ID, row.Version, err)
		}
		rows, err := f.db.Query(`SELECT owner_id,kind,data FROM workspace_content_records WHERE workspace_key=? AND
			((kind='notification' AND resource_id=?) OR (kind='delivery' AND parent_id IN
			(SELECT id FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=?)))`,
			ws, relative, ws, relative)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var owner, kind string
			var raw []byte
			var item struct{ RecipientID, Channel, Category string }
			if err := rows.Scan(&owner, &kind, &raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &item); err != nil {
				t.Fatal(err)
			}
			if owner != item.RecipientID {
				t.Fatalf("%s owner %s recipient %s", kind, owner, item.RecipientID)
			}
			got = append(got, owner+"/"+kind+"/"+item.Channel+item.Category)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		return got
	}
	for _, tc := range []struct {
		name             string
		target, relative int
	}{
		{"parent-closes-child", 0, 1},
		{"last-child-closes-parent", 5, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			single := edit(t, referenceIssue(tc.target), referenceIssue(tc.relative), false)
			batch := edit(t, referenceIssue(tc.target+2), referenceIssue(tc.relative+2), true)
			want := []string{watching + "/delivery/chat", watching + "/delivery/desktop", watching + "/delivery/push", watching + "/notification/statusChanges"}
			if !slices.Equal(single, want) || !slices.Equal(batch, single) {
				t.Fatalf("single %v batch %v want %v", single, batch, want)
			}
		})
	}
}
