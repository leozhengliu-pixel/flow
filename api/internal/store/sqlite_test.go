package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"

	"github.com/alicebob/miniredis/v2"
)

func TestSQLiteStorePersistsStateAndDomainEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	store, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	store.SetWebhookSink(func(string, domain.DomainEvent) {})
	ctx := WithColdWork(t.Context(), "persistence fixture")
	if err := store.MutateWorkspace(ctx, "test-workspace", "webhook.created", "webhook_test", nil, func(data *domain.Bootstrap) error {
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: "webhook_test", URL: "http://localhost", Enabled: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	const issueID = "issue_test"
	err = store.MutateWithAggregate(ctx, "issue.created", map[string]string{"title": "Persist me"}, func(data *domain.Bootstrap) (string, error) {
		issue := data.Issues[0]
		issue.ID = issueID
		issue.Identifier = "TST-999"
		issue.Title = "Persist me"
		data.Issues = append([]domain.Issue{issue}, data.Issues...)
		return issueID, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MutateWorkspace(ctx, "test-workspace", "issue.updated", issueID, map[string]string{"title": "Updated"}, func(data *domain.Bootstrap) error {
		for index := range data.Issues {
			if data.Issues[index].ID == issueID {
				data.Issues[index].Title = "Updated"
				return nil
			}
		}
		return errors.New("issue not found")
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got := reopened.Bootstrap().Issues[0].Title; got != "Updated" {
		t.Fatalf("persisted title = %q", got)
	}
	events, err := reopened.Events(context.Background(), issueID)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Type != "issue.created" || events[0].AggregateID != issueID || events[1].PreviousValues == nil {
		t.Fatalf("unexpected events: %#v", events)
	}
	var previous map[string]any
	if err := json.Unmarshal(events[1].PreviousValues, &previous); err != nil || previous["title"] != "Persist me" {
		t.Fatalf("persisted previous values = %#v err=%v", events[1].PreviousValues, err)
	}
}

func TestEnrichRealtimePayloadPreservesMutationAndAddsEntity(t *testing.T) {
	input := json.RawMessage(`{"changes":{"priority":2}}`)
	entity := map[string]any{"id": "issue_1", "priority": 2}
	encoded := enrichRealtimePayload(input, entity, "issue.updated")
	var payload map[string]any
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["entity"].(map[string]any)["id"] != "issue_1" {
		t.Fatalf("missing realtime entity: %#v", payload)
	}
	if payload["changes"].(map[string]any)["priority"] != float64(2) {
		t.Fatalf("mutation payload was not preserved: %#v", payload)
	}
	deleted := enrichRealtimePayload(nil, nil, "issue.deleted")
	var deletedPayload map[string]any
	if err := json.Unmarshal(deleted, &deletedPayload); err != nil || deletedPayload["deleted"] != true {
		t.Fatalf("deleted marker = %#v err=%v", deletedPayload, err)
	}
}

func TestProjectProgressHistoriesPersistAndRefreshOnIssueMutation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	store, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}

	seed, ok := store.BootstrapFor("test-workspace")
	if !ok {
		t.Fatal("test workspace is missing")
	}
	projectIndex := slices.IndexFunc(seed.Projects, func(project domain.Project) bool { return project.ID == "project_aut" })
	if projectIndex < 0 || len(seed.Projects[projectIndex].IssueCountHistory) != 0 {
		t.Fatal("workspace copy must contain the project header only")
	}
	latest := func(s *SQLiteStore) domain.ProjectProgressHistory {
		t.Helper()
		result, err := s.BeginProjectProgressRead(t.Context(), "test-workspace", "", nil, "project_aut", ProjectProgressWindow{Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer result.Close()
		return result.History
	}
	if len(latest(store).IssueCountHistory) != 1 {
		t.Fatal("project progress history was not generated")
	}
	issueID := seed.Issues[0].ID
	err = store.MutateWorkspace(WithColdWork(t.Context(), "progress fixture"), "test-workspace", "issue.updated", issueID, nil, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == issueID })
		if index < 0 {
			return errors.New("issue not found")
		}
		completedAt := time.Now().UTC()
		// Progress counts the issue's workflow state as the catalog has it.
		state := slices.IndexFunc(data.States, func(state domain.WorkflowState) bool {
			return state.Type == "completed" && (state.TeamID == "" || state.TeamID == data.Issues[index].Team.ID)
		})
		if state < 0 {
			return errors.New("no completed state")
		}
		data.Issues[index].State = data.States[state]
		data.Issues[index].CompletedAt = &completedAt
		data.Issues[index].UpdatedAt = completedAt
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	updated := latest(store)
	if len(updated.CompletedScopeHistory) != 1 {
		t.Fatal("project progress history was not refreshed")
	}
	if got := updated.CompletedScopeHistory[0].Value; got < 1 {
		t.Fatalf("completed history value = %v, want at least 1", got)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if !reflect.DeepEqual(latest(reopened), updated) {
		t.Fatal("project progress history was not persisted")
	}
}

func TestOpenSQLiteStartsWithoutFixtureWorkspace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	repository, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	account := repository.Account()
	if len(account.Workspaces) != 0 {
		t.Fatalf("new database created fixture workspaces: %#v", account.Workspaces)
	}
	if account.Viewer.ID == "" {
		t.Fatal("new database did not provide an onboarding viewer")
	}
	created, err := repository.CreateWorkspace(context.Background(), "First workspace", "first-workspace", "us")
	if err != nil {
		t.Fatal(err)
	}
	if created.Workspace.URLKey != "first-workspace" || created.Viewer.ID != account.Viewer.ID {
		t.Fatalf("workspace created from onboarding state = %#v", created)
	}
}

func TestWorkspaceStateSizeLimitRejectsOversizedMutation(t *testing.T) {
	repository, err := OpenDatabase(DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "flow.db"), FixtureProfile: "none", MaxOpenConns: 1, MaxStateBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	if _, err := repository.CreateWorkspace(context.Background(), "Oversized Workspace", "oversized", "us"); err == nil || !strings.Contains(err.Error(), "workspace state exceeds") {
		t.Fatalf("workspace state limit error=%v", err)
	}
}

func TestSQLitePerformancePragmasAndIndexes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "perf.db")
	repository, err := OpenDatabase(DatabaseConfig{Driver: "sqlite", Path: path, FixtureProfile: "none", MaxOpenConns: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	var journalMode string
	if err := repository.db.QueryRowContext(t.Context(), `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatal(err)
	}
	if journalMode != "wal" {
		t.Fatalf("journal mode = %q, want wal", journalMode)
	}
	var synchronous int
	if err := repository.db.QueryRowContext(t.Context(), `PRAGMA synchronous`).Scan(&synchronous); err != nil {
		t.Fatal(err)
	}
	if synchronous != 1 { // NORMAL is SQLite value 1.
		t.Fatalf("synchronous = %d, want NORMAL (1)", synchronous)
	}
	for _, name := range []string{
		"workspace_states_updated_idx",
		"domain_events_created_idx",
		"team_memberships_role_idx",
		"workspace_invitations_workspace_created_idx",
	} {
		var count int
		if err := repository.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, name).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("index %s missing", name)
		}
	}
}

func TestSchemaMigrationsAreVersionedAndIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	repository, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := repository.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	// The 36 core schema entries include the issue comment thread lookup (49)
	// and issue label tombstones (51).
	// Also count eight catalog, journal and timestamp entries and 16 data
	// migrations, including the credential exchange access key collection (1043).
	// Also include the three content-key and authorization trigger migrations.
	// Include the project update parent lookup (52), collection version capture (53)
	// event aggregate field (54), progress coverage (55), search source stamps (56) and project split state (57).
	// SQLite also shares root parsing across collection versions (58).
	const want = 70
	if count != want {
		t.Fatalf("schema migration count = %d, want %d", count, want)
	}
	if err := repository.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("schema migration count after reopen = %d, want %d", count, want)
	}
	if applied, err := reopened.migrationApplied(t.Context(), recordJournalSeedCursorVersion); err != nil || applied {
		t.Fatalf("external journal seed cursor migration on SQLite: applied=%t, err=%v", applied, err)
	}
	if applied, err := reopened.migrationApplied(t.Context(), mysqlJournalInlinePolicyVersion); err != nil || applied {
		t.Fatalf("MySQL inline policy migration on SQLite: applied=%t, err=%v", applied, err)
	}
	if applied, err := reopened.migrationApplied(t.Context(), mysqlOAuthClientIndexVersion); err != nil || applied {
		t.Fatalf("MySQL OAuth client index migration on SQLite: applied=%t, err=%v", applied, err)
	}
	if applied, err := reopened.migrationApplied(t.Context(), issueLabelTombstoneSchemaVersion); err != nil || !applied {
		t.Fatalf("issue label tombstone migration on SQLite: applied=%t, err=%v", applied, err)
	}
	for _, legacy := range []struct {
		name, migration string
		hasPublicTeams  bool
	}{
		{"policy", "scope record journal authorization epochs to policy changes", false},
		{"webhook", "webhook public team routing", true},
	} {
		t.Run(legacy.name+"-at-version-43", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "flow.db")
			old, err := OpenSQLiteTestFixture(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			if _, err := old.db.Exec(`DELETE FROM schema_migrations WHERE version IN (44, ?)`, recordJournalScopedPolicyVersion); err != nil {
				t.Fatal(err)
			}
			if _, err := old.db.Exec(`INSERT INTO schema_migrations(version, name, applied_at) VALUES (43, ?, ?)`, legacy.migration, formatStoredTime(time.Now())); err != nil {
				t.Fatal(err)
			}
			if !legacy.hasPublicTeams {
				if _, err := old.db.Exec(`ALTER TABLE webhook_deliveries DROP COLUMN public_team_ids`); err != nil {
					t.Fatal(err)
				}
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			upgraded, err := OpenSQLiteTestFixture(path)
			if err != nil {
				t.Fatal(err)
			}
			defer upgraded.Close()
			if err := upgraded.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil || count != want+1 {
				t.Fatalf("upgraded schema migration count = %d, want %d: %v", count, want+1, err)
			}
			if err := upgraded.db.QueryRow(`SELECT COUNT(public_team_ids) FROM webhook_deliveries`).Scan(&count); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("issue comment lookup after journal version 48", func(t *testing.T) {
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), "flow.db")
		previous, err := OpenSQLiteTestFixture(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = previous.Close() })
		for _, statement := range []string{
			`DROP INDEX issue_comment_subscription_idx`,
			`DELETE FROM schema_migrations WHERE version IN (48, 49)`,
		} {
			if _, err := previous.db.ExecContext(ctx, statement); err != nil {
				t.Fatal(err)
			}
		}
		const journalName = "keep authorization current on first document insert"
		appliedAt := formatStoredTime(time.Now())
		if _, err := previous.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(48,?,?)`, journalName, appliedAt); err != nil {
			t.Fatal(err)
		}
		if err := previous.Close(); err != nil {
			t.Fatal(err)
		}
		upgraded, err := OpenSQLiteTestFixture(path)
		if err != nil {
			t.Fatal(err)
		}
		defer upgraded.Close()
		var count int
		if err := upgraded.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations
			WHERE (version=48 AND name=? AND applied_at=?) OR (version=49 AND name='issue comment thread lookup')`, journalName, appliedAt).Scan(&count); err != nil || count != 2 {
			t.Fatalf("journal and thread lookup migration rows = %d, want 2: %v", count, err)
		}
		if err := upgraded.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='issue_comment_subscription_idx'`).Scan(&count); err != nil || count != 1 {
			t.Fatalf("thread lookup indexes = %d, want 1: %v", count, err)
		}
	})
}

func TestCoordinatedStoresReloadBeforeMutation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "coordinated.db")
	first, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	redisServer := miniredis.RunT(t)
	firstCoordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redisServer.Addr()}, Prefix: "store-test", ConnectTimeout: time.Second, LockTTL: time.Second, LockWait: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer firstCoordinator.Close()
	secondCoordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redisServer.Addr()}, Prefix: "store-test", ConnectTimeout: time.Second, LockTTL: time.Second, LockWait: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer secondCoordinator.Close()
	first.SetWorkspaceCoordinator(firstCoordinator)
	second.SetWorkspaceCoordinator(secondCoordinator)

	data := first.Bootstrap()
	issueID := data.Issues[0].ID
	ctx := WithColdWork(t.Context(), "coordination fixture")
	if err := first.MutateWorkspace(ctx, data.Workspace.URLKey, "test.title", issueID, nil, func(next *domain.Bootstrap) error {
		next.Issues[0].Title = "coordinated title"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := second.MutateWorkspace(ctx, data.Workspace.URLKey, "test.priority", issueID, nil, func(next *domain.Bootstrap) error {
		next.Issues[0].Priority = 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := first.ReloadWorkspace(t.Context(), data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	updated, _ := first.BootstrapFor(data.Workspace.URLKey)
	if updated.Issues[0].Title != "coordinated title" || updated.Issues[0].Priority != 1 {
		t.Fatalf("coordinated mutations lost data: %#v", updated.Issues[0])
	}

	created, err := first.CreateWorkspace(t.Context(), "Coordinated workspace", "coordinated-workspace", "us")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.CreateWorkspace(t.Context(), "Duplicate", "coordinated-workspace", "us"); err == nil {
		t.Fatal("catalog lock allowed a duplicate workspace key")
	}
	workspace := created.Workspace
	workspace.Name = "Renamed workspace"
	if _, err := second.UpdateWorkspace(t.Context(), created.Workspace.URLKey, workspace); err != nil {
		t.Fatal(err)
	}
	if err := first.ReloadAllWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if reloaded, ok := first.BootstrapFor(created.Workspace.URLKey); !ok || reloaded.Workspace.Name != "Renamed workspace" {
		t.Fatalf("coordinated workspace update = %#v, %v", reloaded.Workspace, ok)
	}
	if err := first.DeleteWorkspace(t.Context(), created.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	if err := second.ReloadAllWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := second.BootstrapFor(created.Workspace.URLKey); ok {
		t.Fatal("deleted workspace remained in a remote cache")
	}
}

func TestSQLiteStoreWorkspaceLifecycleAndIsolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	repository, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.CreateWorkspace(context.Background(), "Design Systems", "design-systems", "eu")
	if err != nil {
		t.Fatal(err)
	}
	if created.Workspace.URLKey != "design-systems" || created.Workspace.Region != "eu" || len(created.Issues) != 0 || len(created.Teams) != 1 {
		t.Fatalf("new workspace bootstrap = %#v", created)
	}
	if created.UserSettings == nil || created.NotificationPreferences == nil || created.Reviews == nil || created.Drafts == nil || created.AgentSkills == nil || created.CustomEmojis == nil {
		t.Fatalf("new workspace returned nullable frontend collections: %#v", created)
	}
	err = repository.MutateWorkspace(WithColdWork(t.Context(), "workspace lifecycle fixture"), "design-systems", "issue.created", "workspace_test_issue", nil, func(data *domain.Bootstrap) error {
		issue := domain.Issue{ID: "workspace_test_issue", Identifier: data.Teams[0].Key + "-1", Number: 1, Title: "Isolated issue", Team: data.Teams[0], State: data.States[1], Creator: data.Viewer}
		data.Issues = append(data.Issues, issue)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	legacy, ok := repository.BootstrapFor("test-workspace")
	if !ok || slices.ContainsFunc(legacy.Issues, func(issue domain.Issue) bool { return issue.ID == "workspace_test_issue" }) {
		t.Fatalf("issue leaked into test-workspace: %#v", legacy.Issues)
	}
	if err := repository.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	isolated, ok := reopened.BootstrapFor("design-systems")
	if !ok || len(isolated.Issues) != 1 || isolated.Issues[0].Title != "Isolated issue" {
		t.Fatalf("isolated workspace did not persist: %#v", isolated.Issues)
	}
	if got := len(reopened.Account().Workspaces); got != 2 {
		t.Fatalf("workspace count = %d", got)
	}
	if err := reopened.DeleteWorkspace(context.Background(), "design-systems"); err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.BootstrapFor("design-systems"); ok {
		t.Fatal("deleted workspace still exists")
	}
	if err := reopened.DeleteWorkspace(context.Background(), "test-workspace"); err != nil {
		t.Fatal(err)
	}
	account := reopened.Account()
	if len(account.Workspaces) != 0 || account.Viewer.ID == "" {
		t.Fatalf("zero-workspace account = %#v", account)
	}
	if _, err := reopened.CreateWorkspace(context.Background(), "Fresh Start", "fresh-start", "us"); err != nil {
		t.Fatalf("create after zero-workspace state: %v", err)
	}
}

func TestBootstrapForUserProjectsTeamStatesAndPrivateNotificationData(t *testing.T) {
	store, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	seed, ok := store.BootstrapFor("test-workspace")
	if !ok || len(seed.Teams) == 0 || len(seed.Users) < 2 {
		t.Fatalf("unexpected test-workspace seed: teams=%d users=%d", len(seed.Teams), len(seed.Users))
	}
	viewerID := seed.Viewer.ID
	otherUserID := seed.Users[1].ID
	teamID := seed.Teams[0].ID

	ctx := WithColdWork(t.Context(), "bootstrap projection fixture")
	err = store.MutateWorkspace(ctx, "test-workspace", "test.bootstrap_projection", teamID, nil, func(data *domain.Bootstrap) error {
		teamStates := make([]domain.WorkflowState, 0, len(data.States))
		for index, state := range data.States {
			state.ID = "team_state_" + state.ID
			state.TeamID = teamID
			state.Position = float64(index)
			teamStates = append(teamStates, state)
		}
		data.States = append(data.States, teamStates...)
		data.NotificationPreferences = map[string]domain.NotificationPreferences{
			viewerID:    {UserID: viewerID},
			otherUserID: {UserID: otherUserID},
		}
		data.NotificationDeliveries = []domain.NotificationDelivery{
			{ID: "delivery_viewer", RecipientID: viewerID},
			{ID: "delivery_other", RecipientID: otherUserID},
		}
		data.Notifications = []domain.Notification{
			{ID: "notification_viewer", RecipientID: viewerID},
			{ID: "notification_other", RecipientID: otherUserID},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	projected, ok, err := store.BootstrapForUser(ctx, "test-workspace", viewerID)
	if err != nil || !ok {
		t.Fatalf("bootstrap projection failed: ok=%v err=%v", ok, err)
	}
	if len(projected.States) != len(seed.States) {
		t.Fatalf("projected states=%d, want %d team states", len(projected.States), len(seed.States))
	}
	if slices.ContainsFunc(projected.States, func(state domain.WorkflowState) bool { return state.TeamID == "" || state.TeamID != teamID }) {
		t.Fatalf("projected states contain canonical or foreign states: %#v", projected.States)
	}
	if len(projected.NotificationPreferences) != 1 || projected.NotificationPreferences[viewerID].UserID != viewerID {
		t.Fatalf("private preferences leaked: %#v", projected.NotificationPreferences)
	}
	if len(projected.NotificationDeliveries) != 1 || projected.NotificationDeliveries[0].RecipientID != viewerID {
		t.Fatalf("private deliveries leaked: %#v", projected.NotificationDeliveries)
	}
	if len(projected.Notifications) != 1 || projected.Notifications[0].RecipientID != viewerID {
		t.Fatalf("private notifications leaked: %#v", projected.Notifications)
	}
}

func TestOmitDirectoryExcludedTeamsDropsOrgLeafAndRetiredPayload(t *testing.T) {
	retired := time.Now().UTC()
	data := domain.Bootstrap{
		Viewer: domain.User{ID: "admin"},
		Teams: []domain.Team{
			{ID: "team-xw", Name: "业务线"},
			{ID: "team_hr_750ec2f0c6d179114a0e1e32", Name: "智造生产节点", Key: "X988G", ExternalSource: "hr:org:node:00013902", Private: true},
			{ID: "team_hr_dc_site", Name: "职场", Key: "DC1", ExternalSource: "hr:org:dc:0001"},
			{ID: "retired-team", Name: "旧团队", RetiredAt: &retired},
			{ID: "team_hr_mine", Name: "我的叶子", ExternalSource: "hr:org:node:mine"},
		},
		TeamMembers: []domain.TeamMember{{TeamID: "team_hr_mine", UserID: "admin", Role: "member"}},
		States: []domain.WorkflowState{
			{ID: "xw-todo", TeamID: "team-xw"},
			{ID: "node-todo", TeamID: "team_hr_750ec2f0c6d179114a0e1e32"},
			{ID: "dc-todo", TeamID: "team_hr_dc_site"},
			{ID: "retired-todo", TeamID: "retired-team"},
			{ID: "mine-todo", TeamID: "team_hr_mine"},
			{ID: "global-todo"},
		},
		TeamSettings: map[string]domain.TeamSettings{
			"team-xw":                          {TeamID: "team-xw"},
			"team_hr_750ec2f0c6d179114a0e1e32": {TeamID: "team_hr_750ec2f0c6d179114a0e1e32"},
			"team_hr_dc_site":                  {TeamID: "team_hr_dc_site"},
			"retired-team":                     {TeamID: "retired-team"},
			"team_hr_mine":                     {TeamID: "team_hr_mine"},
		},
		CycleSettings: map[string]domain.CycleSettings{
			"team_hr_750ec2f0c6d179114a0e1e32": {},
			"team-xw":                          {},
		},
	}
	OmitDirectoryExcludedTeams(&data)
	if len(data.Teams) != 2 {
		t.Fatalf("teams=%d want 2: %#v", len(data.Teams), data.Teams)
	}
	if slices.ContainsFunc(data.Teams, func(team domain.Team) bool {
		return team.ID == "team_hr_750ec2f0c6d179114a0e1e32" || team.ID == "team_hr_dc_site" || team.ID == "retired-team"
	}) {
		t.Fatalf("excluded teams leaked: %#v", data.Teams)
	}
	if !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == "team_hr_mine" }) {
		t.Fatal("member org-leaf team was dropped")
	}
	if len(data.States) != 3 || slices.ContainsFunc(data.States, func(state domain.WorkflowState) bool {
		return state.ID == "node-todo" || state.ID == "dc-todo" || state.ID == "retired-todo"
	}) {
		t.Fatalf("states not projected: %#v", data.States)
	}
	if _, ok := data.TeamSettings["team_hr_750ec2f0c6d179114a0e1e32"]; ok {
		t.Fatal("leaf team settings leaked")
	}
	if _, ok := data.CycleSettings["team_hr_750ec2f0c6d179114a0e1e32"]; ok {
		t.Fatal("leaf cycle settings leaked")
	}
	if !teamVisibleToUser(data, "team-xw", "admin", "admin") {
		t.Fatal("admin lost ordinary team")
	}
	if teamVisibleToUser(domain.Bootstrap{Teams: []domain.Team{{ID: "team_hr_750ec2f0c6d179114a0e1e32", ExternalSource: "hr:org:node:00013902"}}}, "team_hr_750ec2f0c6d179114a0e1e32", "admin", "admin") {
		t.Fatal("admin still sees org leaf without membership")
	}
}

func TestFilterBootstrapTeamsHidesPrivateTeamDocuments(t *testing.T) {
	data := domain.Bootstrap{
		ViewerRole: "member",
		Teams:      []domain.Team{{ID: "public-team"}, {ID: "private-team", Private: true}},
		Documents: []domain.Document{
			{ID: "public-doc", TeamIDs: []string{"public-team"}},
			{ID: "private-doc", TeamIDs: []string{"private-team"}},
			{ID: "workspace-doc"},
		},
	}
	filterBootstrapTeams(&data, sameTeamScope(map[string]bool{"public-team": true}), false)
	if slices.ContainsFunc(data.Documents, func(document domain.Document) bool { return document.ID == "private-doc" }) {
		t.Fatal("private team document leaked")
	}
	if !slices.ContainsFunc(data.Documents, func(document domain.Document) bool { return document.ID == "public-doc" }) || !slices.ContainsFunc(data.Documents, func(document domain.Document) bool { return document.ID == "workspace-doc" }) {
		t.Fatalf("visible documents were filtered: %#v", data.Documents)
	}
}

func TestFilterBootstrapTeamsHidesPrivateReviewLinkTypes(t *testing.T) {
	linkTypes := map[string]string{"public-issue": "related", "private-issue": "contributes"}
	data := domain.Bootstrap{
		ViewerRole: "member",
		Teams:      []domain.Team{{ID: "public-team"}, {ID: "private-team", Private: true}},
		Issues:     []domain.Issue{{ID: "public-issue", Team: domain.Team{ID: "public-team"}}, {ID: "private-issue", Team: domain.Team{ID: "private-team"}}},
		Reviews:    []domain.CodeReview{{ID: "review", IssueIDs: []string{"public-issue", "private-issue"}, IssueLinkTypes: linkTypes}},
	}
	filterBootstrapTeams(&data, sameTeamScope(map[string]bool{"public-team": true}), false)
	if len(data.Reviews) != 1 || len(data.Reviews[0].IssueLinkTypes) != 1 || data.Reviews[0].IssueLinkTypes["public-issue"] != "related" {
		t.Fatalf("review link types were not projected: %#v", data.Reviews)
	}
	if len(linkTypes) != 2 {
		t.Fatal("projection changed the source review metadata")
	}
}

func TestFilterBootstrapTeamsRedactsHiddenCollaborationData(t *testing.T) {
	privateParent := "private-parent"
	data := domain.Bootstrap{
		Viewer:     domain.User{ID: "viewer"},
		ViewerRole: "member",
		Teams:      []domain.Team{{ID: "public-team"}, {ID: privateParent, Private: true}},
		Documents: []domain.Document{
			{ID: "public-doc", TeamIDs: []string{"public-team"}},
			{ID: "private-doc", TeamIDs: []string{privateParent}},
		},
		Issues: []domain.Issue{
			{ID: "public-issue", Team: domain.Team{ID: "public-team"}, Relations: []domain.IssueRelation{{ID: "rel-public", RelatedIssueID: "private-issue"}}},
			{ID: "private-issue", Team: domain.Team{ID: privateParent}},
		},
		Comments: map[string][]domain.Comment{
			"public-issue":  {{ID: "comment-public"}},
			"private-issue": {{ID: "comment-private"}},
			"public-doc":    {{ID: "comment-doc"}},
			"private-doc":   {{ID: "comment-private-doc"}},
		},
		Activities: map[string][]domain.ActivityEvent{
			"public-issue":  {{ID: "activity-public"}},
			"private-issue": {{ID: "activity-private"}},
		},
		ProjectRelations: []domain.ProjectRelation{
			{ID: "project-rel", ProjectID: "hidden-project", RelatedProjectID: "public-project"},
		},
	}
	filterBootstrapTeams(&data, sameTeamScope(map[string]bool{"public-team": true}), false)
	if _, ok := data.Comments["private-issue"]; ok {
		t.Fatal("private issue comments leaked")
	}
	if _, ok := data.Comments["private-doc"]; ok {
		t.Fatal("private document comments leaked")
	}
	if _, ok := data.Activities["private-issue"]; ok {
		t.Fatal("private issue activity leaked")
	}
	if len(data.Issues[0].Relations) != 0 {
		t.Fatalf("relation to hidden issue leaked: %#v", data.Issues[0].Relations)
	}
	if len(data.ProjectRelations) != 0 {
		t.Fatalf("relation to hidden project leaked: %#v", data.ProjectRelations)
	}
}
