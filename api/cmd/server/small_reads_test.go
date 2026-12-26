package main

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func seedSmallRead(t *testing.T, f initiativeLinkFixture, edit func(*domain.Bootstrap)) {
	t.Helper()
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.small_read", "", nil, func(data *domain.Bootstrap) error {
		edit(data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func observeSmallRead(t *testing.T, f initiativeLinkFixture, action func(context.Context)) {
	t.Helper()
	const size = 12
	seedSmallRead(t, f, func(data *domain.Bootstrap) {
		now := time.Now().UTC()
		for i := range size {
			id := fmt.Sprintf("%s%d", unrelatedReviewPrefix, i)
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("SMALL-%d", i+1), Title: id, Team: data.Teams[0], State: data.States[0], Creator: f.data.Viewer, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: f.data.Viewer, Version: 1, CreatedAt: now}}
		}
	})
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	db := openOutageVerificationDB(t, config)
	for _, table := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		read := reviewEditRead{"SELECT id FROM " + table + " workspace_key=?", []any{f.key}}
		if n := read.unrelatedRows(t, db, config.Driver); n != size {
			t.Fatalf("seeded %d rows in %s", n, table)
		}
	}
	var mu sync.Mutex
	var reads []reviewEditRead
	var statements int
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		statements++
		q = strings.TrimSpace(q)
		if (strings.HasPrefix(q, "SELECT ") || strings.HasPrefix(q, "WITH ")) && (strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ")) {
			reads = append(reads, reviewEditRead{q, slices.Clone(args)})
		}
	})
	action(ctx)
	mu.Lock()
	total, observed := statements, slices.Clone(reads)
	mu.Unlock()
	var issues, content, locks int
	for _, read := range observed {
		n := read.unrelatedRows(t, db, config.Driver)
		if strings.Contains(read.query, " workspace_content_records ") {
			content += n
		} else {
			issues += n
		}
		if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
			locks += n
		}
	}
	t.Logf("%s statements=%d issue/content selects=%d unrelated issues=%d content=%d locked=%d", config.Driver, total, len(observed), issues, content, locks)
	if total == 0 || issues+content != 0 {
		t.Error("want observed SQL with zero unrelated rows")
	}
}

func smallReadActor(f initiativeLinkFixture) mcpActor {
	return mcpActor{WorkspaceKey: f.key, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
}

func TestToolAttachmentDeleteScope(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	issue := f.issueOf(t, f.public)
	a := authRequest[domain.Attachment](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records/"+issue+"/link-attachments", map[string]any{"url": "https://example.test/link", "title": "Link"}, f.key, 201)
	actor := smallReadActor(f)
	observeSmallRead(t, f, func(ctx context.Context) {
		result, err := f.service.callFlowTool(mcpRouteContext(ctx, actor), actor, "delete_attachment", map[string]any{"id": a.ID})
		if err != nil || !reflect.DeepEqual(result, map[string]any{"deleted": true, "id": a.ID}) {
			t.Fatalf("delete: %v, %v", result, err)
		}
	})
}

func TestToolAttachmentDeleteDifferential(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	issue := f.issueOf(t, f.public)
	actor := smallReadActor(f)
	a := domain.Attachment{ID: "small-link", IssueID: issue, Title: "Link", URL: "https://example.test/link", Creator: actor.User, CreatedAt: time.Now().UTC()}
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	reader := scaleTriageWriterFixture{reader: &scaleDatabase{config: config, reader: openOutageVerificationDB(t, config)}}
	ctx := mcpRouteContext(store.WithColdTool(t.Context()), actor)
	var histories []domain.ActivityEvent
	for _, legacy := range []bool{true, false} {
		seedSmallRead(t, f, func(data *domain.Bootstrap) {
			target, err := issueByID(data, issue)
			if err != nil {
				t.Fatal(err)
			}
			target.Attachments = []domain.Attachment{a}
		})
		if legacy {
			_, err := f.service.invokeMCPRouteFor(ctx, actor, http.MethodDelete, "/api/issue-records/"+issue+"/attachments/"+a.ID, map[string]string{"id": issue, "attachmentId": a.ID}, nil, f.service.deleteAttachment)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			limited := actor
			limited.APIKey.TeamRestriction, limited.APIKey.TeamIDs = "selected", []string{f.private}
			if _, err := f.service.callFlowTool(mcpRouteContext(t.Context(), limited), limited, "delete_attachment", map[string]any{"id": a.ID}); err == nil || !strings.Contains(err.Error(), "not found") {
				t.Fatalf("other team: %v", err)
			}
			result, err := f.service.callFlowTool(ctx, actor, "delete_attachment", map[string]any{"id": a.ID})
			if err != nil || !reflect.DeepEqual(result, map[string]any{"deleted": true, "id": a.ID}) {
				t.Fatalf("delete: %v, %v", result, err)
			}
		}
		data, ok := f.repository.BootstrapFor(f.key)
		if !ok || len(findIssue(t, data.Issues, issue).Attachments) != 0 {
			t.Fatal("attachment still present")
		}
		histories = nil
		for _, entry := range data.Activities[issue] {
			if entry.Type == "attachment.deleted" {
				histories = append(histories, entry)
			}
		}
	}
	if len(histories) != 2 || histories[0].Actor.ID != histories[1].Actor.ID || !reflect.DeepEqual(histories[0].Metadata, histories[1].Metadata) {
		t.Fatal("deletion activity changed")
	}
	for _, q := range []string{
		"SELECT aggregate_id,payload FROM domain_events WHERE workspace_id=? AND event_type='attachment.deleted'",
		"SELECT actor_id,user_id,resource_type,resource_id,result,metadata FROM audit_events WHERE workspace_id=? AND action='attachment.deleted'",
	} {
		rows := reader.rows(t, q, f.data.Workspace.ID)
		if len(rows) == 0 && strings.Contains(q, "audit_events") {
			continue
		}
		if len(rows) != 2 || !reflect.DeepEqual(rows[0], rows[1]) {
			t.Errorf("different deletion records for %s (%d)", q, len(rows))
		}
	}
}
