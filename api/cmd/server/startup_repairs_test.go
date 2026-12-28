package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestStartupRepairsDuringIssueEdits(t *testing.T) {
	useProductionAggregateLookups(t)
	var small, large [2]editRead
	t.Run("small", func(t *testing.T) { small = runStartupRepairs(t, 0) })
	t.Run("large", func(t *testing.T) { large = runStartupRepairs(t, 1000) })
	for i, name := range []string{"initiatives", "webhooks"} {
		if small[i].rows == 0 || large[i].rows == 0 || large[i].runs > small[i].runs || large[i].rows > small[i].rows {
			t.Errorf("%s under lock: statements %d to %d, rows %d to %d", name, small[i].runs, large[i].runs, small[i].rows, large[i].rows)
		}
	}
}

func runStartupRepairs(t *testing.T, extra int) (cost [2]editRead) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	// A title-only PATCH uses SQL write admission on a coordinated server.
	editor := projectDetailPeer(t, config, t.Name())
	seed := editor.store
	host := httptest.NewServer(newHandler(editor))
	t.Cleanup(host.Close)
	base := scaleCreateFixture(t, seed, editor, host)
	ws, team := base.data.Workspace.URLKey, base.data.Teams[0].ID
	f := initiativeLinkFixture{scalePlatformFixture: base, key: ws}
	issues := []string{f.issueOf(t, team), f.issueOf(t, team)}
	client := "flow_client_" + ws
	hookID := managedWebhookID(ws, client)
	seed.SetWebhookSink(nil)
	// Grow external issues and label bodies at fixed metadata key count.
	if err := seed.MutateWorkspace(workspaceFixtureContext(ctx), ws, "test.startup", "", nil, func(data *domain.Bootstrap) error {
		at, owner := data.Workspace.CreatedAt, f.data.Viewer
		data.TeamSettings = map[string]domain.TeamSettings{team: {TeamID: team, Access: "public"}}
		for i := range 200 {
			data.Labels = append(data.Labels, domain.IssueLabel{ID: fmt.Sprintf("label_%03d", i), Name: fmt.Sprintf("Label %d", i),
				Scope: "Workspace", ResourceType: "issue", Description: "Startup label body" + strings.Repeat("x", extra), Color: "#112233", CreatedAt: at})
		}
		for i := range 2500 {
			project := domain.Project{ID: fmt.Sprintf("project_%04d", i), Name: fmt.Sprintf("Project %d", i),
				TeamIDs: []string{team}, Status: data.ProjectStatuses[0], LabelIDs: []string{fmt.Sprintf("label_%03d", i%200)},
				SlugID: fmt.Sprintf("project-%d-%012x", i, i), CreatedAt: at, UpdatedAt: at}
			if i < 2 {
				id := fmt.Sprintf("initiative_%d", i)
				project.Initiatives = []string{id}
				data.Initiatives = append(data.Initiatives, domain.Initiative{ID: id, Name: id, Creator: owner, LabelIDs: project.LabelIDs, ProjectIDs: []string{}})
			}
			data.Projects = append(data.Projects, project)
		}
		app := domain.OAuthApplication{ID: "app-" + client, ClientID: client, Name: "Current", CreatorID: owner.ID, Scopes: []string{"read"},
			WebhookEnabled: true, WebhookURL: "https://example.test/hook", WebhookResourceTypes: []string{"Issue"}, CreatedAt: at, UpdatedAt: at}
		data.OAuthApplications = append(data.OAuthApplications, app)
		data.OAuthAuthorizations = append(data.OAuthAuthorizations, domain.OAuthAuthorization{
			ID: "grant-" + client, ClientID: client, UserID: owner.ID, Scopes: app.Scopes, CreatedAt: at})
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: hookID, Name: "Old", URL: app.WebhookURL,
			ManagedBy: "application", ApplicationID: app.ID, ApplicationClientID: client, TeamRestriction: "selected",
			TeamIDs: []string{team}, ResourceTypes: []string{"issues"}, Enabled: true, CreatorID: owner.ID, CreatedAt: at, UpdatedAt: at})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	batch := make([]domain.Issue, extra)
	for i := range batch {
		batch[i] = domain.Issue{ID: fmt.Sprintf("startup-%d", i), Number: i + 10000, Identifier: fmt.Sprintf("START-%d", i),
			Title: "Other issue", Team: base.data.Teams[0], State: base.data.States[0], Creator: base.data.Viewer, Version: 1}
	}
	db := openOutageVerificationDB(t, config)
	size := pinnedRequestRebind(config.Driver, "SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id LIKE 'startup-%'")
	if err, n := seed.ImportIssues(ctx, ws, batch), countRows(t, db, size, ws); err != nil || n != extra {
		t.Fatalf("external issues=%d, want %d: %v", n, extra, err)
	}
	repo := openScaleServerTestStore(t, config)
	s := &server{store: repo, uploadPath: t.TempDir()}
	newTestHandler(t, s)
	var marker domain.DomainEvent
	repo.SetWebhookSink(func(key string, event domain.DomainEvent) {
		if key == ws && event.Type == "webhook.updated" {
			marker = event
		}
	})
	// Queue the webhook behind repair and pause each at its first locked SQL for a PATCH.
	type passKey struct{}
	queued, signal := context.WithCancel(ctx)
	var held [2]atomic.Bool
	var edit [2]chan context.CancelFunc
	var done [2]chan struct{}
	var reads [2][]meetingRead
	repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(c context.Context, key string, apply func() error) error {
		i, ok := c.Value(passKey{}).(int)
		if !ok || key != ws {
			return apply()
		}
		if i == 1 {
			signal()
			<-done[0]
		} else {
			<-queued.Done()
		}
		held[i].Store(true)
		defer held[i].Store(false)
		return apply()
	}))
	plans := store.ColdPublishFieldPlansForTesting()
	initial := plans["initiatives"]
	inc, full, _ := store.ColdPublishCountsForTesting()
	for i := range 2 {
		edit[i], done[i] = make(chan context.CancelFunc, 1), make(chan struct{})
		var mu sync.Mutex
		work := store.WithSQLStatementArgsObserverForTesting(context.WithValue(ctx, passKey{}, i), func(q string, args []any) {
			q = strings.Join(strings.Fields(q), " ")
			if i == 1 && strings.Contains(q, "FROM domain_events ") && !strings.Contains(q, " id IN (") && !strings.Contains(q, " id=?") {
				t.Error("unbounded event read during webhook repair")
			}
			if !held[i].Load() {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			cost[i].runs++
			if cost[i].runs == 1 {
				pause, resume := context.WithCancel(ctx)
				edit[i] <- resume
				<-pause.Done()
			}
			if strings.HasPrefix(q, "SELECT ") && strings.Contains(q, " FROM ") {
				reads[i] = append(reads[i], meetingRead{q, slices.Clone(args)})
			}
		})
		workers.Go(func() {
			defer close(done[i])
			defer close(edit[i])
			if i == 0 {
				s.repairInitiativeLinks(work)
			} else {
				defer signal()
				scheduler, release := beginMetadataOutputReads(store.WithColdWork(work, "delivery-scheduler"))
				defer release()
				s.reconcileApplicationWebhookBatch(scheduler, []string{ws}, false, true)
			}
		})
	}
	for i, name := range []string{"initiatives", "webhooks"} {
		resume, ok := <-edit[i]
		if !ok {
			t.Fatalf("%s ran no locked SQL", name)
		}
		unlock := seed.HoldWriteLockForTesting()
		w, waits := issueWriteWithoutWaiting(t, base, http.MethodPatch, "/api/issue-records/"+issues[i], fmt.Sprintf(`{"title":%q}`, name))
		unlock()
		saved, err := seed.IssueRecord(ctx, ws, issues[i])
		if w.Code != http.StatusOK || waits != 0 || err != nil || saved.Title != name {
			t.Errorf("%s: status=%d waits=%d stored=%q err=%v", name, w.Code, waits, saved.Title, err)
		}
		counts := store.CountAggregateResolutionForTesting()
		fields, decodes := store.ColdDecodeCacheStatsForTesting()["fieldDecodes"], repo.WorkspaceMetadataDecodes()
		resume()
		<-done[i]
		if got := counts(); i == 1 && got != (store.AggregateResolutionCounts{}) {
			t.Errorf("batch marker searched workspace records: %+v", got)
		}
		if repo.WorkspaceMetadataDecodes() != decodes || store.ColdDecodeCacheStatsForTesting()["fieldDecodes"] != fields {
			t.Errorf("%s decoded a workspace or cold field under lock", name)
		}
		after := store.ColdPublishFieldPlansForTesting()
		for field, totals := range after {
			if field != name && totals != plans[field] {
				t.Errorf("%s republished unrelated field %s", name, field)
			}
		}
		plans = after
		// Replay without row locks. The empty marker matches every returned row.
		for _, read := range reads[i] {
			n := read.count(t, db, config.Driver, "", "Startup label body", "Other issue")
			cost[i].rows += n[""]
			if n["Startup label body"]+n["Other issue"] != 0 {
				t.Errorf("%s read unrelated payloads", name)
			}
		}
	}
	next, reloads, _ := store.ColdPublishCountsForTesting()
	if !repo.SmallRecordWritesEnabled() || !repo.RecordJournalReady() || next-inc != 1 || reloads != full || plans["initiatives"] == initial {
		t.Errorf("initiative publications=%d full reloads=%d", next-inc, reloads-full)
	}
	hook, err := repo.WebhookForDelivery(ctx, ws, hookID)
	if err != nil || !hook.Enabled || hook.Name != "Current" || hook.ApplicationClientID != client || !slices.Equal(hook.ResourceTypes, []string{"issues"}) ||
		marker.AggregateID != "application_webhooks" || marker.ID == "" {
		t.Fatalf("webhook name=%q marker=%q err=%v", hook.Name, marker.AggregateID, err)
	}
	var lookups int
	lookup := store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		lookups++
		if !strings.Contains(q, "WHERE e.id=? AND w.workspace_key=?") || len(args) != 2 || args[0] != marker.ID || args[1] != ws {
			t.Error("expected the published event by ID")
		}
	})
	kind, aggregate, err := repo.WebhookDeliveryEventReference(lookup, ws, marker.ID)
	if err != nil || kind != marker.Type || aggregate != marker.AggregateID || lookups != 1 {
		t.Errorf("stored marker=%q/%q statements=%d err=%v", kind, aggregate, lookups, err)
	}
	data, _ := repo.BootstrapForContext(ctx, ws)
	for i, name := range []string{"initiatives", "webhooks"} {
		checkInitiativeLink(t, "after startup", data, fmt.Sprintf("project_%04d", i), fmt.Sprintf("initiative_%d", i), true)
		if row, err := repo.IssueRecord(ctx, ws, issues[i]); err != nil || row.Title != name {
			t.Errorf("lost edit %d: %q, %v", i, row.Title, err)
		}
	}
	return cost
}
