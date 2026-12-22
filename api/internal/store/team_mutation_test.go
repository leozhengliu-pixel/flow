package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func bulkTeamSettings(id string) domain.TeamSettings {
	return domain.TeamSettings{TeamID: id, Timezone: "Etc/UTC", EstimateType: "notUsed", Access: "public",
		MembershipRestriction: "open", SettingsPermission: "allMembers", LabelPermission: "allMembers",
		TemplatePermission: "allMembers", AgentSkillPermission: "allMembers", LoopPermission: "allMembers",
		MemberPermission: "allMembers", SlackNotifications: map[string]bool{}, PRAutomations: map[string]string{},
		StaleMonths: 6, AutoArchiveMonths: 6, ProgressOrder: "first", TriageAction: "none",
		ReleaseAutomations: []domain.TeamAutomationRule{}, TriageRules: []domain.TeamAutomationRule{},
		AgentSkills: []domain.TeamAgentSkill{}, ResolvedSummaries: true, ShowInitiatives: true}
}

// seedBulkTeams grows a workspace to the requested size through the ordinary
// mutation path so tests can measure the scoped team path at scale.
func seedBulkTeams(tb testing.TB, repo *SQLiteStore, teams int) string {
	tb.Helper()
	ctx := WithColdWork(context.Background(), "bulk team fixture")
	data := repo.Bootstrap()
	key := data.Workspace.URLKey
	baseStates := make([]domain.WorkflowState, 0, len(data.States))
	for _, state := range data.States {
		if state.TeamID == "" {
			baseStates = append(baseStates, state)
		}
	}
	extraTeams := make([]domain.Team, 0, teams)
	states := make([]domain.WorkflowState, 0, teams*len(baseStates))
	settings := make(map[string]domain.TeamSettings, teams)
	cycles := make(map[string]domain.CycleSettings, teams)
	for i := 0; i < teams; i++ {
		id := fmt.Sprintf("bulk-team-%05d", i)
		extraTeams = append(extraTeams, domain.Team{ID: id, Name: id, Key: fmt.Sprintf("BT%04d", i)})
		settings[id] = bulkTeamSettings(id)
		cycles[id] = domain.CycleSettings{DurationWeeks: 2, StartsOn: 1, UpcomingCount: 2, Capacity: 4}
		for j, state := range baseStates {
			clone := state
			clone.ID = fmt.Sprintf("%s-state-%d", id, j)
			clone.TeamID = id
			states = append(states, clone)
		}
	}
	err := repo.MutateWorkspace(WithColdWork(ctx, "team fixture"), key, "alm.org_teams_imported", "seed", nil, func(next *domain.Bootstrap) error {
		next.Teams = append(next.Teams, extraTeams...)
		for id, value := range settings {
			next.TeamSettings[id] = value
		}
		for id, value := range cycles {
			next.CycleSettings[id] = value
		}
		next.States = append(next.States, states...)
		return nil
	})
	if err != nil {
		tb.Fatal(err)
	}
	return key
}

func createScopedTeam(t *testing.T, repo *SQLiteStore, workspace, id string) {
	t.Helper()
	err := repo.MutateWorkspace(WithColdWork(t.Context(), "team fixture"), workspace, "team.created", id, nil, func(next *domain.Bootstrap) error {
		next.Teams = append(next.Teams, domain.Team{ID: id, Name: id, Key: id})
		next.TeamSettings[id] = bulkTeamSettings(id)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func patchTeamParent(t *testing.T, repo *SQLiteStore, workspace, teamID, parentID string) {
	t.Helper()
	err := repo.MutateWorkspace(WithColdWork(t.Context(), "team fixture"), workspace, "team.settings_updated", teamID, map[string]string{"parentTeamId": parentID}, func(next *domain.Bootstrap) error {
		settings := next.TeamSettings[teamID]
		settings.ParentTeamID = parentID
		next.TeamSettings[teamID] = settings
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestTeamCreatedMutationWritesOnlyChangedRecords(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 120)
	writes := auditWrites(t, repo)
	createScopedTeam(t, repo, key, "scoped-team")
	if changes := writes(); !reflect.DeepEqual(changes, map[string]int{"workspace_metadata_records": 2}) {
		t.Fatalf("team created amplified writes: %+v", changes)
	}
	metadata, _ := repo.WorkspaceMetadata(key)
	if len(metadata.Teams) != 122 || metadata.Teams[len(metadata.Teams)-1].ID != "scoped-team" {
		t.Fatal("created team missing from the snapshot")
	}
	if err := repo.ReloadAllWorkspaces(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reloaded := repo.Bootstrap(); len(reloaded.Teams) != 122 {
		t.Fatal("reload lost the created team")
	}
}

func TestTeamSettingsFieldMutationWritesOneRecord(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 120)
	child := "bulk-team-00000"
	writes := auditWrites(t, repo)
	err = repo.MutateWorkspace(WithColdWork(t.Context(), "team fixture"), key, "team.settings_updated", child, map[string]string{"timezone": "Asia/Shanghai"}, func(next *domain.Bootstrap) error {
		settings := next.TeamSettings[child]
		settings.Timezone = "Asia/Shanghai"
		next.TeamSettings[child] = settings
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if changes := writes(); !reflect.DeepEqual(changes, map[string]int{"workspace_metadata_records": 1}) {
		t.Fatalf("settings patch amplified writes: %+v", changes)
	}
	if err := repo.ReloadAllWorkspaces(context.Background()); err != nil {
		t.Fatal(err)
	}
	if repo.Bootstrap().TeamSettings[child].Timezone != "Asia/Shanghai" {
		t.Fatal("timezone was not persisted")
	}
}

func TestTeamSettingsNoopDoesNotWrite(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 80)
	child := "bulk-team-00000"
	current := repo.Bootstrap().TeamSettings[child].Timezone
	writes := auditWrites(t, repo)
	err = repo.MutateWorkspace(WithColdWork(t.Context(), "team fixture"), key, "team.settings_updated", child, map[string]string{"timezone": current}, func(next *domain.Bootstrap) error {
		settings := next.TeamSettings[child]
		settings.Timezone = current
		next.TeamSettings[child] = settings
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if changes := writes(); len(changes) != 0 {
		t.Fatalf("no-op settings patch wrote rows: %+v", changes)
	}
}

func TestScopedTeamSettingsPatchRollbackPreservesCycleSettings(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	workspace := seedBulkTeams(t, repo, 1)
	teamID := "bulk-team-00000"
	want := repo.Bootstrap().CycleSettings[teamID]
	if want.DurationWeeks != 2 {
		t.Fatal("missing cycle settings fixture")
	}
	patchErr := errors.New("invalid settings patch")
	ctx := WithTeamSettingsPatch(WithColdWork(t.Context(), "team settings fixture"), nil, nil)
	err = repo.MutateWorkspace(ctx, workspace, "team.settings_updated", teamID, domain.TeamSettingsMutationInput{}, func(*domain.Bootstrap) error {
		return patchErr
	})
	if !errors.Is(err, patchErr) {
		t.Fatal("patch did not return its validation error", err)
	}
	if got := repo.Bootstrap().CycleSettings[teamID]; !reflect.DeepEqual(got, want) {
		t.Fatal("invalid settings patch changed installed cycle settings")
	}
}

func TestTeamSettingsParentMutationWritesOneRecordAndSyncsAncestors(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	key := seedBulkTeams(t, repo, 120)
	data := repo.Bootstrap()
	child, parent := "bulk-team-00000", "bulk-team-00001"
	if _, err := repo.db.ExecContext(ctx, `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,?,?)`,
		data.Workspace.ID, child, data.Viewer.ID, "member", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	writes := auditWrites(t, repo)
	err = repo.MutateWorkspace(WithColdWork(ctx, "team fixture"), key, "team.settings_updated", child, map[string]string{"parentTeamId": parent}, func(next *domain.Bootstrap) error {
		settings := next.TeamSettings[child]
		settings.ParentTeamID = parent
		next.TeamSettings[child] = settings
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if changes := writes(); !reflect.DeepEqual(changes, map[string]int{"workspace_metadata_records": 1}) {
		t.Fatalf("parent patch amplified writes: %+v", changes)
	}
	var propagated int
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?`,
		data.Workspace.ID, parent, data.Viewer.ID).Scan(&propagated); err != nil {
		t.Fatal(err)
	}
	if propagated != 1 {
		t.Fatal("ancestor membership was not propagated")
	}
	if err := repo.ReloadAllWorkspaces(ctx); err != nil {
		t.Fatal(err)
	}
	reloaded := repo.Bootstrap()
	if reloaded.TeamSettings[child].ParentTeamID != parent {
		t.Fatal("reload lost the parent assignment")
	}
}

// Reparenting C must still see grandchild G; a wrong Teams scan in descendantTeamIDs drops G.
func TestTeamSettingsParentPatchKeepsDescendant(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	key := repo.Bootstrap().Workspace.URLKey
	parent, child, grandchild, other := "team-p", "team-c", "team-g", "team-t"
	createScopedTeam(t, repo, key, parent)
	createScopedTeam(t, repo, key, child)
	createScopedTeam(t, repo, key, grandchild)
	createScopedTeam(t, repo, key, other)
	patchTeamParent(t, repo, key, child, parent)
	patchTeamParent(t, repo, key, grandchild, child)
	data := repo.Bootstrap()
	if _, err := repo.db.ExecContext(ctx, `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,?,?)`,
		data.Workspace.ID, grandchild, data.Viewer.ID, "member", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	writes := auditWrites(t, repo)
	patchTeamParent(t, repo, key, child, other)
	if changes := writes(); !reflect.DeepEqual(changes, map[string]int{"workspace_metadata_records": 1}) {
		t.Fatalf("parent patch amplified writes: %+v", changes)
	}
	live, _ := repo.WorkspaceMetadata(key)
	if live.TeamSettings[child].ParentTeamID != other || live.TeamSettings[grandchild].ParentTeamID != child {
		t.Fatal("parent patch lost the P/C/G chain")
	}
	if got := domain.TeamDescendantIDs(&live, child); !slices.Contains(got, grandchild) {
		t.Fatalf("TeamDescendantIDs(%s)=%v, want %s", child, got, grandchild)
	}
	if got := descendantTeamIDs(&live, child); !slices.Contains(got, grandchild) {
		t.Fatalf("descendantTeamIDs(%s)=%v, want %s", child, got, grandchild)
	}
	var propagated int
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?`,
		data.Workspace.ID, other, data.Viewer.ID).Scan(&propagated); err != nil {
		t.Fatal(err)
	}
	if propagated != 1 {
		t.Fatal("membership sync did not follow grandchild after parent patch")
	}
}

func TestTeamMetadataMutationKeepsSnapshotAndStorageInSync(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	key := seedBulkTeams(t, repo, 120)
	ctx = WithColdWork(ctx, "team fixture")
	err = repo.MutateWorkspace(ctx, key, "team.created", "sync-team", nil, func(next *domain.Bootstrap) error {
		next.Teams = append(next.Teams, domain.Team{ID: "sync-team", Name: "sync-team", Key: "SCP"})
		settings := bulkTeamSettings("sync-team")
		settings.SlackNotifications = map[string]bool{"#general": true}
		next.TeamSettings["sync-team"] = settings
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = repo.MutateWorkspace(ctx, key, "team.updated", "sync-team", map[string]string{"name": "Renamed"}, func(next *domain.Bootstrap) error {
		for index := range next.Teams {
			if next.Teams[index].ID == "sync-team" {
				next.Teams[index].Name = "Renamed"
				next.Teams[index].Color = "#112233"
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = repo.MutateWorkspace(ctx, key, "team.settings_updated", "sync-team", map[string]string{"parentTeamId": "bulk-team-00000"}, func(next *domain.Bootstrap) error {
		settings := next.TeamSettings["sync-team"]
		settings.ParentTeamID = "bulk-team-00000"
		settings.SlackNotifications["#alerts"] = true
		next.TeamSettings["sync-team"] = settings
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	live, _ := repo.WorkspaceMetadata(key)
	if live.TeamSettings["sync-team"].SlackNotifications["#alerts"] != true || live.TeamSettings["sync-team"].ParentTeamID != "bulk-team-00000" {
		t.Fatal("nested settings change was not applied")
	}
	if err := repo.ReloadAllWorkspaces(ctx); err != nil {
		t.Fatal(err)
	}
	stored, _ := repo.WorkspaceMetadata(key)
	if !reflect.DeepEqual(live.Teams, stored.Teams) || !reflect.DeepEqual(live.TeamSettings, stored.TeamSettings) || !reflect.DeepEqual(live.States, stored.States) {
		t.Fatal("reload diverged from the in-memory snapshot")
	}
}

func TestTeamMetadataMutationRollsBackOnCallbackError(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	key := seedBulkTeams(t, repo, 40)
	before, _ := repo.WorkspaceMetadata(key)
	err = repo.MutateWorkspace(WithColdWork(ctx, "team fixture"), key, "team.created", "rolled-back", nil, func(next *domain.Bootstrap) error {
		next.Teams = append(next.Teams, domain.Team{ID: "rolled-back", Name: "Rolled back", Key: "RBK"})
		next.TeamSettings["rolled-back"] = bulkTeamSettings("rolled-back")
		return errors.New("abort")
	})
	if err == nil {
		t.Fatal("failed callback reported success")
	}
	after, _ := repo.WorkspaceMetadata(key)
	if len(after.Teams) != len(before.Teams) {
		t.Fatal("rollback leaked into the live snapshot")
	}
	if _, leaked := after.TeamSettings["rolled-back"]; leaked {
		t.Fatal("rollback leaked settings into the live snapshot")
	}
	var persisted int
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='teams' AND record_key=?`, key, "rolled-back").Scan(&persisted); err != nil {
		t.Fatal(err)
	}
	if persisted != 0 {
		t.Fatal("rollback persisted a record")
	}
}

// Creation shares slice backing arrays with the live snapshot; appends write
// past the exposed length. Run under -race to prove concurrent readers cannot
// observe a torn snapshot.
func TestTeamMetadataMutationConcurrentSnapshotReaders(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 40)
	stop := make(chan struct{})
	var readers sync.WaitGroup
	readers.Add(1)
	go func() {
		defer readers.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			data, ok := repo.BootstrapFor(key)
			if !ok || len(data.Teams) < 40 {
				t.Error("snapshot reader lost the workspace")
				return
			}
		}
	}()
	for index := 0; index < 40; index++ {
		createScopedTeam(t, repo, key, fmt.Sprintf("team_concurrent%02d", index))
	}
	close(stop)
	readers.Wait()
	if data, _ := repo.BootstrapFor(key); len(data.Teams) != 81 {
		t.Fatal("concurrent mutations lost created teams")
	}
}

func TestTeamMetadataWriteCountStaysConstantAsWorkspaceGrows(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 60)
	writes := auditWrites(t, repo)
	createScopedTeam(t, repo, key, "scale-small")
	small := writes()
	seedBulkTeams(t, repo, 540)
	writes()
	createScopedTeam(t, repo, key, "scale-large")
	large := writes()
	if !reflect.DeepEqual(small, large) {
		t.Fatalf("write count grew with workspace size: small=%+v large=%+v", small, large)
	}
}

// A creation reads every team and its settings, so its cost grows with them,
// and from 2,000 teams the metadata work budget refuses it. It must work at
// 1,000 teams and grow no faster than their number.
func TestTeamCreateCostWithTeamCount(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a thousand teams")
	}
	if raceDetector {
		t.Skip("persisting thousands of teams is too slow under the race detector")
	}
	measure := func(teams int, behind bool) float64 {
		t.Helper()
		path := filepath.Join(t.TempDir(), "flow.db")
		repo, err := OpenSQLiteTestFixture(path)
		if err != nil {
			t.Fatal(err)
		}
		defer repo.Close()
		previousStateBytes, previousTransactionBytes := repo.maxStateBytes, repo.db.maxTransactionBytes
		repo.maxStateBytes, repo.db.maxTransactionBytes = 1<<30, 0
		key := seedBulkTeams(t, repo, teams)
		repo.maxStateBytes, repo.db.maxTransactionBytes = previousStateBytes, previousTransactionBytes
		ctx := ContextWithActor(t.Context(), repo.Bootstrap().Viewer)
		create := func(repo *SQLiteStore, id, teamKey string) {
			if err := repo.CreateTeamRecords(ctx, key, nil, TeamCreateWrite{TeamID: id}, func(next *domain.Bootstrap) error {
				next.Teams = append(next.Teams, domain.Team{ID: id, Name: id, Key: teamKey})
				next.TeamSettings[id] = bulkTeamSettings(id)
				return nil
			}); err != nil {
				t.Fatalf("creation %s with %d teams, behind=%t: %v", id, teams, behind, err)
			}
		}
		if behind {
			peer, err := OpenSQLiteTestFixture(path)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			create(peer, "peer-team", "PEER")
			if err := repo.checkResidentMutationCopy(ctx, key); err != errMutationCopyStale {
				t.Fatalf("the server is not behind: %v", err)
			}
		}
		var n int
		return testing.AllocsPerRun(5, func() {
			n++
			create(repo, fmt.Sprintf("alloc-team-%d-%d", teams, n), "ALC")
		})
	}
	for _, behind := range []bool{false, true} {
		small, large := measure(250, behind), measure(1000, behind)
		t.Logf("team.created allocs, behind=%t: 250=%.0f 1000=%.0f", behind, small, large)
		if small <= 0 || large > small*4 {
			t.Errorf("team.created allocs grew faster than the teams, behind=%t: 250=%.0f 1000=%.0f", behind, small, large)
		}
	}
}

func importOrgTeamBatch(t *testing.T, repo *SQLiteStore, workspace, prefix string, n int) int {
	t.Helper()
	return importOrgTeamBatchContext(t.Context(), t, repo, workspace, prefix, n)
}

func importOrgTeamBatchContext(ctx context.Context, t *testing.T, repo *SQLiteStore, workspace, prefix string, n int) int {
	t.Helper()
	data := repo.Bootstrap()
	baseStates := make([]domain.WorkflowState, 0, len(data.States))
	for _, state := range data.States {
		if state.TeamID == "" {
			baseStates = append(baseStates, state)
		}
	}
	err := repo.MutateWorkspace(WithColdWork(ctx, "team fixture"), workspace, "alm.org_teams_imported", prefix, map[string]int{"count": n}, func(next *domain.Bootstrap) error {
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("%s-%02d", prefix, i)
			next.Teams = append(next.Teams, domain.Team{ID: id, Name: id, Key: fmt.Sprintf("IM%02d", i), ExternalSource: "hr:org:node:" + id})
			next.TeamSettings[id] = bulkTeamSettings(id)
			next.CycleSettings[id] = domain.CycleSettings{DurationWeeks: 2, StartsOn: 1, UpcomingCount: 2, Capacity: 4}
			for j, state := range baseStates {
				clone := state
				clone.ID = fmt.Sprintf("%s-state-%d", id, j)
				clone.TeamID = id
				next.States = append(next.States, clone)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n * (3 + len(baseStates))
}

func TestOrgTeamImportWritesOnlyChangedRecords(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 80)
	before := len(repo.Bootstrap().Teams)
	writes := auditWrites(t, repo)
	want := importOrgTeamBatch(t, repo, key, "imp-a", 10)
	changes := writes()
	if changes["workspace_metadata_records"] != want || changes["workspace_states"] != 0 || changes["issue_records"] != 0 {
		t.Fatalf("org team import amplified writes: %+v want metadata=%d", changes, want)
	}
	if err := repo.ReloadAllWorkspaces(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := len(repo.Bootstrap().Teams); got != before+10 {
		t.Fatalf("reload lost imported teams: got=%d want=%d", got, before+10)
	}
}

func TestOrgTeamImportWriteCountStaysConstantAsWorkspaceGrows(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 60)
	writes := auditWrites(t, repo)
	importOrgTeamBatch(t, repo, key, "imp-small", 10)
	small := writes()
	seedBulkTeams(t, repo, 540)
	writes()
	importOrgTeamBatch(t, repo, key, "imp-large", 10)
	large := writes()
	if !reflect.DeepEqual(small, large) {
		t.Fatalf("import write count grew with workspace size: small=%+v large=%+v", small, large)
	}
	if small["workspace_states"] != 0 {
		t.Fatalf("import rewrote workspace snapshot: %+v", small)
	}
}

// An org team import writes only the imported records: it runs the same
// write statements whether the catalog holds 40 or 400 teams, and the COLD
// publication that follows patches the teams and states it installed rather
// than reloading the workspace or rebuilding those collections. Counts, not
// wall time, so a loaded machine cannot fail it.
func TestOrgTeamImportStaysFastWithLargeCatalog(t *testing.T) {
	type importCost struct {
		writes              int
		incremental, full   int64
		teamsAndStatesPatch [2]int64
	}
	measure := func(catalog int) importCost {
		t.Helper()
		repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), fmt.Sprintf("import-%d.db", catalog)))
		if err != nil {
			t.Fatal(err)
		}
		defer repo.Close()
		key := seedBulkTeams(t, repo, catalog)
		var writes atomic.Int64
		ctx := WithSQLStatementObserver(t.Context(), func(query string) {
			verb, _, _ := strings.Cut(strings.TrimSpace(query), " ")
			switch strings.ToUpper(verb) {
			case "INSERT", "UPDATE", "DELETE", "REPLACE":
				writes.Add(1)
			}
		})
		incremental, full, _ := ColdPublishCountsForTesting()
		plans := ColdPublishFieldPlansForTesting()
		importOrgTeamBatchContext(ctx, t, repo, key, "imp-fast", 10)
		incrementalAfter, fullAfter, _ := ColdPublishCountsForTesting()
		plansAfter := ColdPublishFieldPlansForTesting()
		cost := importCost{writes: int(writes.Load()), incremental: incrementalAfter - incremental, full: fullAfter - full}
		for index, field := range []string{"teams", "states"} {
			patched, rebuilt := plansAfter[field][0]-plans[field][0], plansAfter[field][1]-plans[field][1]
			if rebuilt == 0 {
				cost.teamsAndStatesPatch[index] = patched
			}
		}
		return cost
	}
	catalog := 400
	if raceDetector {
		catalog = 160
	}
	small, large := measure(40), measure(catalog)
	want := importCost{writes: small.writes, incremental: 1, teamsAndStatesPatch: [2]int64{1, 1}}
	for size, cost := range map[int]importCost{40: small, catalog: large} {
		if cost.writes == 0 || cost != want {
			t.Fatalf("org team import with %d teams: %+v, want %+v (the import grew with the catalog)", size, cost, want)
		}
	}
}

func TestUserAndProjectImportWritesOnlyAppendedRecords(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 40)
	writes := auditWrites(t, repo)
	err = repo.MutateWorkspace(WithColdWork(t.Context(), "team fixture"), key, "alm.users_imported", "users", nil, func(next *domain.Bootstrap) error {
		for i := 0; i < 8; i++ {
			id := fmt.Sprintf("imported-user-%d", i)
			next.Users = append(next.Users, domain.User{ID: id, Name: id, DisplayName: id, Email: id + "@example.test", Active: true})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if changes := writes(); changes["workspace_metadata_records"] != 8 || changes["workspace_states"] != 0 {
		t.Fatalf("user import amplified writes: %+v", changes)
	}
	err = repo.MutateWorkspace(WithColdWork(t.Context(), "team fixture"), key, "alm.projects_imported", "projects", nil, func(next *domain.Bootstrap) error {
		for i := 0; i < 5; i++ {
			id := fmt.Sprintf("imported-project-%d", i)
			next.Projects = append(next.Projects, domain.Project{ID: id, Name: id})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if changes := writes(); changes["workspace_metadata_records"] != 5 || changes["workspace_states"] != 0 {
		t.Fatalf("project import amplified writes: %+v", changes)
	}
	if err := repo.ReloadAllWorkspaces(context.Background()); err != nil {
		t.Fatal(err)
	}
	reloaded := repo.Bootstrap()
	if !slices.ContainsFunc(reloaded.Users, func(user domain.User) bool { return user.ID == "imported-user-0" }) {
		t.Fatal("imported user missing after reload")
	}
	if !slices.ContainsFunc(reloaded.Projects, func(project domain.Project) bool { return project.ID == "imported-project-0" }) {
		t.Fatal("imported project missing after reload")
	}
}

func TestOrgTeamImportPersistsRenameAndPrivacy(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 40)
	id := "bulk-team-00000"
	writes := auditWrites(t, repo)
	err = repo.MutateWorkspace(WithColdWork(t.Context(), "team fixture"), key, "alm.org_teams_imported", "rename", nil, func(next *domain.Bootstrap) error {
		for i := range next.Teams {
			if next.Teams[i].ID != id {
				continue
			}
			next.Teams[i].Name = "Renamed"
			next.Teams[i].Private = true
			settings := next.TeamSettings[id]
			settings.Access = "private"
			next.TeamSettings[id] = settings
			return nil
		}
		return errors.New("missing team")
	})
	if err != nil {
		t.Fatal(err)
	}
	if changes := writes(); changes["workspace_metadata_records"] != 2 || changes["workspace_states"] != 0 {
		t.Fatalf("rename/privacy import amplified writes: %+v", changes)
	}
	if err := repo.ReloadAllWorkspaces(context.Background()); err != nil {
		t.Fatal(err)
	}
	reloaded := repo.Bootstrap()
	if team := reloaded.Teams[domain.TeamIndex(&reloaded, id)]; team.Name != "Renamed" || !team.Private {
		t.Fatalf("imported team update lost: %#v", team)
	}
	if reloaded.TeamSettings[id].Access != "private" {
		t.Fatal("imported privacy setting lost")
	}
}

func TestOrgTeamImportUpdateWriteCountStaysConstantAsWorkspaceGrows(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 60)
	rename := func(id, name string) {
		t.Helper()
		if err := repo.MutateWorkspace(WithColdWork(t.Context(), "team fixture"), key, "alm.org_teams_imported", "rename", nil, func(next *domain.Bootstrap) error {
			for i := range next.Teams {
				if next.Teams[i].ID == id {
					next.Teams[i].Name = name
					return nil
				}
			}
			return errors.New("missing team")
		}); err != nil {
			t.Fatal(err)
		}
	}
	writes := auditWrites(t, repo)
	rename("bulk-team-00000", "Small catalog name")
	small := writes()
	importOrgTeamBatch(t, repo, key, "grow", 540)
	writes()
	rename("bulk-team-00001", "Large catalog name")
	large := writes()
	if !reflect.DeepEqual(small, large) {
		t.Fatalf("import update write count grew with workspace size: small=%+v large=%+v", small, large)
	}
	if small["workspace_metadata_records"] != 1 || small["workspace_states"] != 0 {
		t.Fatalf("import update amplified writes: %+v", small)
	}
}

func TestOrgTeamImportNoopDoesNotWrite(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 30)
	id := "bulk-team-00000"
	current := repo.Bootstrap()
	index := domain.TeamIndex(&current, id)
	writes := auditWrites(t, repo)
	err = repo.MutateWorkspace(WithColdWork(t.Context(), "team fixture"), key, "alm.org_teams_imported", "noop", nil, func(next *domain.Bootstrap) error {
		next.Teams[index].Name = current.Teams[index].Name
		next.TeamSettings[id] = current.TeamSettings[id]
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if changes := writes(); len(changes) != 0 {
		t.Fatalf("no-op import wrote rows: %+v", changes)
	}
}

func TestUserAndProjectImportPersistsUpdates(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 20)
	err = repo.MutateWorkspace(WithColdWork(t.Context(), "team fixture"), key, "alm.users_imported", "users", nil, func(next *domain.Bootstrap) error {
		next.Users = append(next.Users, domain.User{ID: "imported-user", Name: "imported-user", DisplayName: "Imported", Email: "imported@example.test", Active: true})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = repo.MutateWorkspace(WithColdWork(t.Context(), "team fixture"), key, "alm.projects_imported", "projects", nil, func(next *domain.Bootstrap) error {
		next.Projects = append(next.Projects, domain.Project{ID: "imported-project", Name: "Imported project", Description: "Original"})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	writes := auditWrites(t, repo)
	err = repo.MutateWorkspace(WithColdWork(t.Context(), "user import fixture"), key, "alm.users_imported", "users", nil, func(next *domain.Bootstrap) error {
		for i := range next.Users {
			if next.Users[i].ID == "imported-user" {
				next.Users[i].DisplayName = "Updated user"
				next.Users[i].Active = false
				return nil
			}
		}
		return errors.New("missing user")
	})
	if err != nil {
		t.Fatal(err)
	}
	if changes := writes(); changes["workspace_metadata_records"] != 1 || changes["workspace_states"] != 0 {
		t.Fatalf("user update amplified writes: %+v", changes)
	}
	err = repo.MutateWorkspace(WithColdWork(t.Context(), "project import fixture"), key, "alm.projects_imported", "projects", nil, func(next *domain.Bootstrap) error {
		for i := range next.Projects {
			if next.Projects[i].ID == "imported-project" {
				next.Projects[i].Name = "Updated ALM project project-000"
				next.Projects[i].Description = "Updated description"
				return nil
			}
		}
		return errors.New("missing project")
	})
	if err != nil {
		t.Fatal(err)
	}
	if changes := writes(); changes["workspace_metadata_records"] != 1 || changes["workspace_states"] != 0 {
		t.Fatalf("project update amplified writes: %+v", changes)
	}
	if err := repo.ReloadAllWorkspaces(context.Background()); err != nil {
		t.Fatal(err)
	}
	reloaded := repo.Bootstrap()
	if !slices.ContainsFunc(reloaded.Users, func(user domain.User) bool {
		return user.ID == "imported-user" && user.DisplayName == "Updated user" && !user.Active
	}) {
		t.Fatal("imported user update lost")
	}
	if !slices.ContainsFunc(reloaded.Projects, func(project domain.Project) bool {
		return project.ID == "imported-project" && project.Name == "Updated ALM project project-000"
	}) {
		t.Fatal("imported project update lost")
	}
}

func deleteScopedTeam(t *testing.T, repo *SQLiteStore, workspace, teamID string) {
	t.Helper()
	err := repo.MutateWorkspace(WithColdWork(t.Context(), "team fixture"), workspace, "team.deleted", teamID, nil, func(next *domain.Bootstrap) error {
		return ApplyTeamDeletion(next, teamID)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestTeamDeletedWritesOnlyThatTeam(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 40)
	before := len(repo.Bootstrap().Teams)
	writes := auditWrites(t, repo)
	deleteScopedTeam(t, repo, key, "bulk-team-00000")
	live := repo.Bootstrap()
	if domain.TeamIndex(&live, "bulk-team-00001") < 0 || live.TeamByKey["bt0001"] != "bulk-team-00001" {
		t.Fatalf("team directory was rebuilt incorrectly: index=%d key=%q", domain.TeamIndex(&live, "bulk-team-00001"), live.TeamByKey["bt0001"])
	}
	changes := writes()
	if changes["workspace_states"] != 0 || changes["issue_records"] != 0 {
		t.Fatalf("team delete rewrote the catalog: %+v", changes)
	}
	if changes["workspace_metadata_records"] == 0 || changes["workspace_metadata_records"] > 40 {
		t.Fatalf("team delete write count is not bounded to the team: %+v", changes)
	}
	var events int
	if err := repo.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM domain_events WHERE event_type='team.deleted' AND aggregate_id=?`, "bulk-team-00000").Scan(&events); err != nil || events != 1 {
		t.Fatalf("team.deleted events=%d err=%v", events, err)
	}
	if err := repo.ReloadAllWorkspaces(context.Background()); err != nil {
		t.Fatal(err)
	}
	reloaded := repo.Bootstrap()
	if len(reloaded.Teams) != before-1 || domain.TeamIndex(&reloaded, "bulk-team-00000") >= 0 {
		t.Fatalf("deleted team still loaded: %d", len(reloaded.Teams))
	}
	if _, ok := reloaded.TeamSettings["bulk-team-00000"]; ok {
		t.Fatal("deleted team settings survived reload")
	}
}

func TestTeamDeletedWriteCountStaysConstantAsWorkspaceGrows(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 30)
	writes := auditWrites(t, repo)
	deleteScopedTeam(t, repo, key, "bulk-team-00000")
	small := writes()
	importOrgTeamBatch(t, repo, key, "grow", 180)
	writes()
	deleteScopedTeam(t, repo, key, "bulk-team-00001")
	large := writes()
	if !reflect.DeepEqual(small, large) {
		t.Fatalf("team delete write count grew with workspace size: small=%+v large=%+v", small, large)
	}
}

func TestTeamDeletedClearsChildParentAndIssues(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 8)
	patchTeamParent(t, repo, key, "bulk-team-00001", "bulk-team-00000")
	if _, err := repo.db.ExecContext(context.Background(), `INSERT INTO issue_records(workspace_key,id,identifier,team_id,state_id,state_type,priority,assignee_id,project_id,creator_id,cycle_id,parent_id,sort_order,title,archived,version,created_at,updated_at,collection_order,data) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?),(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		key, "owned-issue", "OWN-1", "bulk-team-00000", "", "", 0, "", "", "", "", "", 0, "owned", 0, 0, "", "", 1, []byte(`{}`),
		key, "other-issue", "OTH-1", "bulk-team-00002", "", "", 0, "", "", "", "", "", 0, "other", 0, 0, "", "", 2, []byte(`{}`),
	); err != nil {
		t.Fatal(err)
	}
	deleteScopedTeam(t, repo, key, "bulk-team-00000")
	if err := repo.ReloadAllWorkspaces(context.Background()); err != nil {
		t.Fatal(err)
	}
	reloaded := repo.Bootstrap()
	if reloaded.TeamSettings["bulk-team-00001"].ParentTeamID != "" {
		t.Fatalf("child parent survived: %q", reloaded.TeamSettings["bulk-team-00001"].ParentTeamID)
	}
	var owned, other int
	if err := repo.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND team_id=?`, key, "bulk-team-00000").Scan(&owned); err != nil || owned != 0 {
		t.Fatalf("owned issues=%d err=%v", owned, err)
	}
	if err := repo.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id=?`, key, "other-issue").Scan(&other); err != nil || other != 1 {
		t.Fatalf("unrelated issue=%d err=%v", other, err)
	}
}

// Settings that only change list fields (team agent connectors, triage action
// members) must still be saved.
func TestTeamSettingsListOnlyMutationsPersist(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := seedBulkTeams(t, repo, 3)
	child := "bulk-team-00000"
	connectors := []domain.TeamAgentConnector{{ID: "conn_1", Name: "Docs", URL: "https://mcp.example.com", Enabled: true}}
	mutate := func(change func(*domain.TeamSettings)) domain.TeamSettings {
		t.Helper()
		err := repo.MutateWorkspace(WithColdWork(t.Context(), "team fixture"), key, "team.settings_updated", child, nil, func(next *domain.Bootstrap) error {
			settings := next.TeamSettings[child]
			change(&settings)
			next.TeamSettings[child] = settings
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.ReloadAllWorkspaces(context.Background()); err != nil {
			t.Fatal(err)
		}
		return repo.Bootstrap().TeamSettings[child]
	}
	if saved := mutate(func(settings *domain.TeamSettings) { settings.AgentConnectors = connectors }); !slices.Equal(saved.AgentConnectors, connectors) {
		t.Fatalf("team agent connectors were not persisted: %+v", saved.AgentConnectors)
	}
	if saved := mutate(func(settings *domain.TeamSettings) { settings.TriageActionUserIDs = []string{"user_triage"} }); !slices.Equal(saved.TriageActionUserIDs, []string{"user_triage"}) {
		t.Fatalf("triage action members were not persisted: %+v", saved.TriageActionUserIDs)
	}
}
