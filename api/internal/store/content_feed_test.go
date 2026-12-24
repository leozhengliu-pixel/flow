package store

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// countedSetting counts how often a stored collection is decoded.
type countedSetting struct {
	Rows  any
	Reads *int
}

func (c countedSetting) MarshalJSON() ([]byte, error) {
	*c.Reads++
	return json.Marshal(c.Rows)
}

// A projection reads the reader's posts, meetings and dashboards once and
// leaves the feed's entries alone. The feed adds one read of its entries.
func TestContentFeedIsReadForTheFeedOnly(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	workspace := repo.Bootstrap().Workspace.URLKey
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	data, ok := repo.WorkspaceMetadata(workspace)
	if !ok {
		t.Fatal("no workspace")
	}
	reads := map[string]*int{}
	rows := map[string]any{
		"posts.v1":         []domain.Post{{ID: "post", Title: "Post", CreatedAt: at}},
		meetingsSetting:    []domain.Meeting{{ID: "meeting", Title: "Meeting", StartsAt: at}, {ID: "linked", IssueIDs: []string{"removed"}, StartsAt: at}},
		"dashboards.v1":    []domain.Dashboard{{ID: "dashboard", Name: "Dashboard", Visibility: "workspace"}},
		contentFeedSetting: []domain.FeedItem{{ID: "a", ResourceType: "post", ResourceID: "post"}, {ID: "b", ResourceType: "meeting", ResourceID: "meeting"}, {ID: "c", ResourceType: "dashboard", ResourceID: "dashboard"}, {ID: "d", ResourceType: "meeting", ResourceID: "linked"}},
	}
	data.Settings = map[string]any{}
	for key, value := range rows {
		reads[key] = new(int)
		data.Settings[key] = countedSetting{value, reads[key]}
	}
	check := func(step string, feed int) {
		t.Helper()
		for key, count := range reads {
			want := 1
			if key == contentFeedSetting {
				want = feed
			}
			if *count != want {
				t.Errorf("%s: %s decoded %d times, want %d", step, key, *count, want)
			}
		}
	}
	viewer := domain.WorkspaceMember{User: data.Viewer, Role: "member"}
	projected, err := repo.pagedWorkspaceProjection(t.Context(), data, data.Viewer.ID, &viewer, nil)
	if err != nil {
		t.Fatal(err)
	}
	check("projection", 0)
	if raw, err := json.Marshal(projected.Settings[contentFeedSetting]); err != nil || string(raw) != "[]" {
		t.Errorf("the projection shows stored entries: %s (%v)", raw, err)
	}
	if feed := ContentFeed(projected.Settings); len(feed) != 3 || feed[0].Title != "Post" || feed[1].Title != "Meeting" || feed[2].Title != "Dashboard" {
		t.Errorf("feed = %+v", feed)
	}
	check("feed", 1)
}
