package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestListPageRepeatedDocuments(t *testing.T) {
	// The two copies tie on both public sort fields. Distinct titles
	// identify their positions in the original collection.
	entries := make([]domain.Document, 101)
	for i := range entries {
		entries[i].ID = fmt.Sprintf("doc-%03d", 101-i)
		entries[i].Title = fmt.Sprint(i)
	}
	key := func(doc domain.Document) pageKey {
		return orderedKey("createdAt", doc.ID, doc.CreatedAt, doc.UpdatedAt)
	}
	for _, back := range []bool{false, true} {
		items := slices.Clone(entries)
		q := url.Values{"first": {"250"}}
		if back {
			items[1].ID = items[0].ID
			q = url.Values{"last": {"250"}}
		} else {
			items[100].ID = items[99].ID
		}
		boundary := key(items[99])
		if back {
			boundary = key(items[0])
		}
		legacy, err := decodePageCursor(boundary.cursor("createdAt"), "createdAt")
		if err != nil {
			t.Fatal(err)
		}
		old := pageArgs{Size: 100, OrderBy: "createdAt", After: legacy}
		if back {
			old.Backward, old.After, old.Before = true, nil, legacy
		}
		if page := paginateConnection(items, key, old); len(page.Nodes) != 0 {
			t.Fatal("older cursor must exclude the full tie")
		}
		var got []string
		for range 3 {
			args, err := parsePageArgs(httptest.NewRequest(http.MethodGet, "/api/documents?"+q.Encode(), nil))
			if err != nil {
				t.Fatal(err)
			}
			page := paginateConnection(items, key, args)
			titles := []string{}
			for _, doc := range page.Nodes {
				titles = append(titles, doc.Title)
			}
			if back {
				got = slices.Concat(titles, got)
				if !page.PageInfo.HasPreviousPage || page.PageInfo.StartCursor == nil {
					break
				}
				q.Set("before", *page.PageInfo.StartCursor)
			} else {
				got = append(got, titles...)
				if !page.PageInfo.HasNextPage || page.PageInfo.EndCursor == nil {
					break
				}
				q.Set("after", *page.PageInfo.EndCursor)
			}
		}
		if len(got) != len(items) {
			t.Errorf("backward=%t got %d of %d", back, len(got), len(items))
			continue
		}
		for i, title := range got {
			if title != items[i].Title {
				t.Errorf("backward=%t index=%d got %s", back, i, title)
				break
			}
		}
	}
}

func TestListPageMCPArchive(t *testing.T) {
	repo, actor, ctx := newMCPToolTestContext(t)
	s := &server{store: repo}
	change := func(edit func(*domain.Bootstrap)) {
		t.Helper()
		err := repo.MutateWorkspace(workspaceFixtureContext(ctx), actor.WorkspaceKey, "test.labels", "", nil, func(data *domain.Bootstrap) error {
			edit(data)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	change(func(data *domain.Bootstrap) {
		for i := range 101 {
			name := fmt.Sprintf("page-label-%03d", i)
			data.Labels = append(data.Labels, domain.IssueLabel{ID: name, Name: name, Scope: "workspace", ResourceType: "issue"})
		}
	})
	read := func(cursor string) ([]domain.IssueLabel, string) {
		t.Helper()
		result, err := s.callFlowTool(ctx, actor, "list_issue_labels", map[string]any{"limit": float64(250), "name": "page-label-", "cursor": cursor})
		if err != nil {
			t.Fatal(err)
		}
		var page struct {
			Items      []domain.IssueLabel
			NextCursor string
		}
		if err := jsonClone(result, &page); err != nil {
			t.Fatal(err)
		}
		return page.Items, page.NextCursor
	}
	first, cursor := read("")
	if len(first) != 100 || cursor == "" {
		t.Fatalf("first page has %d rows, cursor %q", len(first), cursor)
	}
	legacy, more := read("100")
	if len(legacy) != 1 || more != "" {
		t.Fatal("expected the final active label from a numeric offset")
	}
	change(func(data *domain.Bootstrap) {
		at := time.Now().UTC()
		for i := range data.Labels {
			if data.Labels[i].ID == first[0].ID || data.Labels[i].ID == first[99].ID {
				data.Labels[i].ArchivedAt = &at
			}
		}
	})
	last, next := read(cursor)
	if len(last) != 1 || last[0].ID != legacy[0].ID || next != "" || slices.ContainsFunc(first, func(label domain.IssueLabel) bool { return label.ID == last[0].ID }) {
		t.Fatalf("expected the remaining active label, got %d rows, cursor %q", len(last), next)
	}
}

func TestListPageMCPInventory(t *testing.T) {
	doc, err := os.ReadFile("../../../docs/list-pages.md")
	if err != nil {
		t.Fatal(err)
	}
	project, ok := flowToolByName("list_projects")
	if !ok || checkFlowToolArgs(project, map[string]any{"limit": float64(50)}) != nil || checkFlowToolArgs(project, map[string]any{"limit": float64(51)}) == nil {
		t.Fatal("check the list_projects input range")
	}
	if !strings.Contains(string(doc), "| `list_projects` | 50 | 50 → 50 |") {
		t.Error("inventory should show the validated list_projects limit")
	}
	for _, tool := range flowToolContract() {
		var schema struct {
			Properties map[string]struct {
				Maximum     int
				Description string
			}
		}
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		if limit := schema.Properties["limit"]; limit.Maximum == 250 && (!strings.Contains(limit.Description, "100") || !strings.Contains(limit.Description, "nextCursor")) {
			t.Errorf("%s should describe the 100-row response cap", tool.Name)
		}
	}
}
