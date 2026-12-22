package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"flow/api/internal/domain"
)

type ZZCost struct{ Statements, Examined, Sent, Micros int64 }

func (s *SQLiteStore) ZZReset(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `TRUNCATE TABLE performance_schema.events_statements_summary_by_digest`)
	return err
}

func (s *SQLiteStore) ZZCosts(ctx context.Context) (map[string]ZZCost, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(LEFT(DIGEST_TEXT,400),'-'),COUNT_STAR,SUM_ROWS_EXAMINED,SUM_ROWS_SENT,SUM_TIMER_WAIT DIV 1000000 FROM performance_schema.events_statements_summary_by_digest WHERE DIGEST_TEXT IS NULL OR DIGEST_TEXT NOT LIKE '%performance_schema%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	costs := map[string]ZZCost{}
	for rows.Next() {
		var text string
		var c ZZCost
		if err := rows.Scan(&text, &c.Statements, &c.Examined, &c.Sent, &c.Micros); err != nil {
			return nil, err
		}
		o := costs[text]
		costs[text] = ZZCost{o.Statements + c.Statements, o.Examined + c.Examined, o.Sent + c.Sent, o.Micros + c.Micros}
	}
	return costs, rows.Err()
}

// ZZCurrent is the test a window read makes for the installed copy.
func (s *SQLiteStore) ZZCurrent(ctx context.Context, workspace string) (bool, error) {
	stamp, _, err := s.accessStampAndEpoch(ctx, workspace)
	if err != nil {
		return false, err
	}
	s.metadataResidency.mu.Lock()
	defer s.metadataResidency.mu.Unlock()
	source := s.metadataResidency.logical[workspace]
	return source != nil && source.Stamp() == stamp && !source.behind.Load(), nil
}

func ZZOperationWork(limit int) { setMetadataOperationWork(limit) }

// ZZFill adds the rows of 1,000 people without the people themselves. The
// large workspace has 200 teams, 1,000 labels and 60 long templates. The other
// one has 20 teams, 100 labels and no long shared text.
func ZZFill(data *domain.Bootstrap, large bool) {
	teams, labels, templates, posts := 200, 1000, 60, 200
	if !large {
		teams, labels, templates, posts = 20, 100, 2, 5
	}
	at := time.Date(2026, 11, 15, 12, 13, 14, 15, time.UTC)
	team := func(i int) string { return fmt.Sprintf("team_%032d", i%teams) }
	userID := func(i int) string { return fmt.Sprintf("user_%032d", i) }
	for i := range teams {
		data.Teams = append(data.Teams, domain.Team{ID: team(i), Key: fmt.Sprintf("K%d", i), Name: fmt.Sprintf("Team number %d", i)})
		data.TeamSettings[team(i)] = domain.TeamSettings{TeamID: team(i), Access: "public"}
		for j := range 6 {
			data.States = append(data.States, domain.WorkflowState{ID: fmt.Sprintf("state_%04d_%d", i, j), TeamID: team(i), Name: "In Progress", Color: "#aabbcc", Type: "started", Position: float64(j)})
		}
	}
	for i := range 1000 {
		data.UserSettings[userID(i)] = defaultUserSettings(userID(i))
		for j := range 5 {
			data.Favorites = append(data.Favorites, domain.Favorite{ID: fmt.Sprintf("favorite_%d_%d", i, j), UserID: userID(i), ResourceType: "project", ResourceID: fmt.Sprintf("project_%05d", i+j), CreatedAt: at})
			data.Subscriptions = append(data.Subscriptions, domain.Subscription{ID: fmt.Sprintf("subscription_%d_%d", i, j), UserID: userID(i), ResourceType: "project", ResourceID: fmt.Sprintf("project_%05d", i+j), Events: []string{"updates", "pulse"}, CreatedAt: at})
		}
	}
	for i := range labels {
		data.Labels = append(data.Labels, domain.IssueLabel{ID: fmt.Sprintf("label_%05d", i), Name: fmt.Sprintf("Label %d", i), Color: "#aabbcc", CreatedAt: at})
	}
	for i := range templates {
		data.DocumentTemplates = append(data.DocumentTemplates, domain.DocumentTemplate{ID: fmt.Sprintf("template_%d", i), TeamID: team(i), Name: "Template", Content: strings.Repeat("Template text. ", 200), ContentData: map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "text": strings.Repeat("Template text. ", 100)}}}, Creator: data.Viewer, CreatedAt: at, UpdatedAt: at})
	}
	for i := range 2 * teams {
		data.TeamPinnedResources = append(data.TeamPinnedResources, domain.TeamPinnedResource{ID: fmt.Sprintf("pin_%d", i), TeamID: team(i), ResourceType: "project", ResourceID: fmt.Sprintf("project_%05d", i), Title: "Pinned", CreatedAt: at, UpdatedAt: at})
	}
	list := []any{}
	for i := range posts {
		list = append(list, map[string]any{"id": fmt.Sprintf("post_%d", i), "title": "Post", "body": strings.Repeat("Post body. ", 60), "teamIds": []any{team(i)}, "createdAt": at.Format(time.RFC3339Nano)})
	}
	data.Settings["posts.v1"] = list
	if large {
		away := map[string]any{}
		for i := range 2000 {
			away[userID(i)] = at.Format(time.RFC3339Nano)
		}
		data.Settings["calendarAvailability"] = away
	}
	for i := range 2500 {
		data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("project_%05d", i), SlugID: fmt.Sprintf("project-%012d", i), Name: fmt.Sprintf("Project %d", i), TeamIDs: []string{team(i)}, LabelIDs: []string{fmt.Sprintf("label_%05d", i%labels)}, Creator: &data.Viewer, Summary: "Summary"})
	}
	for i := range 1500 {
		data.Documents = append(data.Documents, domain.Document{ID: fmt.Sprintf("document_%05d", i), SlugID: fmt.Sprintf("document-%012d", i), Title: fmt.Sprintf("Document %d", i), TeamIDs: []string{team(i)}, Creator: data.Viewer, CreatedAt: at, UpdatedAt: at, SubscriberIDs: []string{data.Viewer.ID}})
		data.Cycles = append(data.Cycles, domain.Cycle{ID: fmt.Sprintf("cycle_%05d", i), Number: i, TeamID: team(i), Name: "Cycle", StartsAt: at, EndsAt: at, CreatedAt: at})
	}
	for i := range 200 {
		data.Initiatives = append(data.Initiatives, domain.Initiative{ID: fmt.Sprintf("initiative_%05d", i), Name: "Initiative", Creator: data.Viewer, ProjectIDs: []string{fmt.Sprintf("project_%05d", i)}, CreatedAt: at})
	}
}
