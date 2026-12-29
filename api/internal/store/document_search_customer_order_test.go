package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestDocumentSearchCustomerOrder(t *testing.T) {
	f, list := projectCustomerScopeFixture(t)
	at := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	public := f.data.Teams[0].ID
	docs := make([]domain.Document, 65)
	for i := range docs {
		id := fmt.Sprintf("fruit-%03d", i)
		team := "private"
		if i == 64 {
			team = public
		}
		docs[i] = domain.Document{ID: id, SlugID: id, Title: "Orchard harvest", Content: "Picking", TeamIDs: []string{team}, Creator: f.data.Viewer, Version: 1, CreatedAt: at, UpdatedAt: at}
	}
	view, policy, _ := documentSearchBatchReader(t, f, docs)
	list.Access, list.TeamIDs = nil, []string{"private"}
	list.Sort, list.Direction, list.Summary, list.Limit = "customerRevenue", "asc", true, 1

	t.Run("issue snapshot during text read", func(t *testing.T) {
		const room = 5 << 20
		free, err := view.HoldMetadataReadWorkForTesting(view.MetadataWorkReadRoomForTesting() - room)
		if err != nil {
			t.Fatal(err)
		}
		defer free()
		page := func() []string {
			t.Helper()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			read, err := view.BeginIssueReadSnapshot(ctx, list.Workspace, &WriteCollections{})
			if err != nil {
				t.Fatalf("issue snapshot with %d bytes free: %v", view.MetadataWorkReadRoomForTesting(), err)
			}
			defer read.Close()
			got, err := view.queryIssueRecordsSQL(read.Context(), list)
			if err != nil || len(got.Items) != 1 || !got.HasMore {
				t.Fatalf("issue page count=%d more=%t err=%v", len(got.Items), got.HasMore, err)
			}
			return issueIDs(got.Items)
		}
		want := page()
		// Finish a single 192-row selection before starting the second reader.
		req := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: list.Workspace}, Types: map[string]bool{"document": true}, Terms: []string{"orchard", "harvest"}, Limit: 160, SkipSharedCache: true}
		texts := 0
		ctx := WithSQLStatementObserver(t.Context(), func(sql string) {
			if strings.Contains(sql, "record_key,SUBSTR(") {
				texts++
				if got := page(); !slices.Equal(got, want) {
					t.Fatalf("issue IDs=%v want %v", got, want)
				}
			}
		})
		got, err := view.SearchMetadata(ctx, policy, req)
		if err != nil || texts != 1 || len(got.Documents) != len(docs) || view.MetadataWorkReadRoomForTesting() != room {
			t.Fatalf("text reads=%d documents=%d err=%v", texts, len(got.Documents), err)
		}
	})

	t.Run("empty issue scope", func(t *testing.T) {
		for _, sort := range []string{"customerCount", "customerImportantCount", "customerRevenue"} {
			req := list
			req.Sort, req.AllowedTeamIDs, req.Cursors = sort, []string{}, true
			got, err := view.queryIssueRecordsSQL(t.Context(), req)
			if err != nil || len(got.Items) != 0 || got.HasMore || got.StartCursor != "" || got.EndCursor != "" || got.NextCursor != "" {
				t.Fatalf("%s empty page count=%d err=%v", sort, len(got.Items), err)
			}
		}
	})
}

func TestDocumentSearchChangedTail(t *testing.T) {
	f := journalScaleDatabase(t)
	at := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	docs := make([]domain.Document, 200)
	public := f.data.Teams[0].ID
	for i := range docs {
		id := fmt.Sprintf("fruit-%03d", i)
		team := "other"
		if i >= 192 {
			team = public
		}
		docs[i] = domain.Document{ID: id, SlugID: id, Title: "Orchard harvest", Content: "Picking", Creator: f.data.Viewer, TeamIDs: []string{team}, Version: 1, CreatedAt: at, UpdatedAt: at}
	}
	view, policy, _ := documentSearchBatchReader(t, f, docs)
	ws := f.data.Workspace.URLKey
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := deleteMetadataRecordRow(t.Context(), tx, ws, metadataRecordKey{"documents", docs[192].ID}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	docs[193].ArchivedAt = &at
	docs[194].Title = "Bananas"
	docs[195].Content = "Revised"
	for i := 193; i <= 195; i++ {
		putSearchFixture(t, f, "documents", docs[i].ID, docs[i])
	}
	for _, archived := range []string{"", "all"} {
		for _, teams := range [][]string{nil, {public}, {}} {
			q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: ws, Archived: archived, AllowedTeamIDs: teams}, Types: map[string]bool{"document": true}, Terms: []string{"orchard", "harvest"}, Limit: 160, SkipSharedCache: true}
			var want []string
			for i, d := range docs {
				if i == 192 || i == 194 || i == 193 && archived == "" || teams != nil && !slices.Contains(teams, d.TeamIDs[0]) {
					continue
				}
				want = append(want, d.ID)
				if len(want) == q.Limit {
					break
				}
			}
			run := func(ref bool) {
				t.Helper()
				if ref {
					free, err := view.HoldMetadataReadWorkForTesting(view.MetadataWorkReadRoomForTesting())
					if err != nil {
						t.Fatal(err)
					}
					defer free()
				}
				lists := 0
				ctx := WithSQLStatementObserver(t.Context(), func(s string) {
					if strings.Contains(s, "metadata_catalog) matching_records") && strings.HasSuffix(s, " LIMIT 4096") {
						lists++
					}
				})
				got, err := view.SearchMetadata(ctx, policy, q)
				if err != nil || len(got.Documents) != len(want) || (lists == 1) != (!ref && teams != nil) || lists > 1 {
					t.Fatalf("archived=%q teams=%#v ref=%t lists=%d count=%d want=%d err=%v", archived, teams, ref, lists, len(got.Documents), len(want), err)
				}
				for i, d := range got.Documents {
					if d.ID != want[i] || d.ID == docs[195].ID && d.Content != "Revised" {
						t.Fatalf("position %d got %s want %s", i, d.ID, want[i])
					}
				}
			}
			run(true)
			run(false)
		}
	}
}
