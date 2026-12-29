package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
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

func batchLabelFixture(t *testing.T, count, size int) (referenceFixture, []string, []string) {
	t.Helper()
	useProductionAggregateLookups(t)
	labels := make([]string, size)
	f := seedReferenceRows(t, count, 1, 3, referenceSeedOptions{
		seedWorkspace: func(d *domain.Bootstrap, _ domain.User, _ []string) {
			for i := range labels {
				id := fmt.Sprintf("area-%04d", i)
				labels[i] = id
				d.Labels = append(d.Labels, domain.IssueLabel{ID: id, Name: id, Scope: "workspace", ResourceType: "issue"})
			}
		},
	})
	ids := make([]string, count)
	for i := range ids {
		ids[i] = referenceIssue(i)
	}
	return f, ids, labels
}

func runLabelReplacement(t *testing.T, f referenceFixture, ids, labels []string, edit func(*domain.Bootstrap) error) error {
	t.Helper()
	update := domain.IssueUpdateInput{LabelIDs: &labels}
	payload := &issueBatchPayload{BatchIssueUpdateInput: domain.BatchIssueUpdateInput{IssueIDs: ids, Update: update}}
	ctx, closeReads := beginIndependentMetadataOutputReads(store.ContextWithActor(t.Context(), f.viewer))
	defer closeReads()
	ctx = store.ContextWithIssueBatchUpdate(store.WithIssueRecordMutations(ctx, ids...), update)
	return f.repository.MutateWorkspace(ctx, f.data.Workspace.URLKey, "issue.batch_updated", "issue_batch_labels", payload, edit)
}

func TestIssueBatchLabelGrowth(t *testing.T) {
	const count = 128
	f, ids, labels := batchLabelFixture(t, count, 1600)
	base := f.repository.MetadataWorkUsedForTesting()
	// The directory reservation alone can cover many copies. Compare with
	// the same selection on one issue to isolate growth across the batch.
	var one int
	if err := runLabelReplacement(t, f, ids[:1], labels, func(*domain.Bootstrap) error {
		one = f.repository.MetadataWorkUsedForTesting() - base
		return store.ErrNoMutation
	}); err != nil || one <= 0 {
		t.Fatalf("single target work=%d err=%v", one, err)
	}
	observed := false
	err := runLabelReplacement(t, f, ids, labels, func(d *domain.Bootstrap) error {
		observed = true
		if len(d.Issues) != count {
			return fmt.Errorf("loaded %d issues", len(d.Issues))
		}
		update := domain.IssueUpdateInput{LabelIDs: &labels}
		replacement := labelsByID(d, labels)
		arrays := map[*domain.IssueLabel]bool{}
		held := 0
		for i := range d.Issues {
			issue := &d.Issues[i]
			if _, err := applyUpdateWithLabels(d, issue, update, replacement); err != nil {
				return err
			}
			if len(issue.Labels) != len(labels) {
				return errors.New("missing labels")
			}
			// Count only the distinct arrays still attached to these issues.
			if first := &issue.Labels[0]; !arrays[first] {
				arrays[first] = true
				held += cap(issue.Labels) * int(reflect.TypeFor[domain.IssueLabel]().Size())
			}
			if len(arrays) != 1 || &issue.Labels[0] != &replacement[0] {
				return fmt.Errorf("issue %d did not retain the replacement", i)
			}
			if charged := f.repository.MetadataWorkUsedForTesting() - base; held > charged {
				return fmt.Errorf("after %d issues, label slots alone hold %d bytes, all work charged %d", i+1, held, charged)
			}
		}
		extra := held - cap(d.Issues[0].Labels)*int(reflect.TypeFor[domain.IssueLabel]().Size())
		// Each additional target still needs its own list of IDs.
		extra += (count - 1) * len(labels) * int(reflect.TypeFor[string]().Size())
		if growth := f.repository.MetadataWorkUsedForTesting() - base - one; growth < extra {
			return fmt.Errorf("additional label slots hold %d bytes, additional work charged %d", extra, growth)
		}
		return store.ErrNoMutation
	})
	if !observed && errors.Is(err, store.ErrMetadataWorkBudget) {
		return
	}
	if err != nil || !observed {
		t.Fatalf("callback reached=%t err=%v", observed, err)
	}
}

// The response contains 81,920 label occurrences. Even the label portion
// alone exceeds 256 MiB if charged as 128 independent copies.
func TestIssueBatchLabelReplacement(t *testing.T) {
	f, ids, labels := batchLabelFixture(t, 128, 640)
	input := domain.BatchIssueUpdateInput{IssueIDs: ids, Update: domain.IssueUpdateInput{LabelIDs: &labels}}
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, f.request(t, http.MethodPost, rowAuthorizationPath, input))
	want := make(map[string][]string, len(ids))
	for _, id := range ids {
		want[id] = labels
	}
	checkBatchLabels(t, w, want, 2)
	ws := f.data.Workspace.URLKey
	for _, id := range []string{ids[0], ids[len(ids)-1]} {
		var raw []byte
		var activity domain.ActivityEvent
		if err := f.db.QueryRow("SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='activity' AND resource_id=?", ws, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &activity); err != nil {
			t.Fatal(err)
		}
		if activity.Metadata["labels"] != strings.Join(labels, ",") || activity.Metadata["addedLabelIds"] != string(mustJSON(t, labels)) {
			t.Fatalf("unexpected label history for %s", id)
		}
		row, err := f.repository.IssueRecord(t.Context(), ws, id)
		if err != nil || row.Version != 2 || !sameStringSet(issueLabelIDs(row.Labels), labels) {
			t.Fatalf("%s version=%d labels=%d err=%v", id, row.Version, len(row.Labels), err)
		}
	}
}

func TestIssueBatchLabelLimit(t *testing.T) {
	f, ids, labels := batchLabelFixture(t, 1000, 1600)
	base := f.repository.MetadataWorkUsedForTesting()
	err := runLabelReplacement(t, f, ids, labels, func(*domain.Bootstrap) error {
		return errors.New("reached callback for an oversized label replacement")
	})
	if !errors.Is(err, store.ErrMetadataWorkBudget) {
		t.Fatalf("expected work budget refusal before callback, got %v", err)
	}
	if held := f.repository.MetadataWorkUsedForTesting() - base; held != 0 {
		t.Fatalf("retained %d bytes after refusal", held)
	}
}
