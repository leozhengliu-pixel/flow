package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

func TestScaleIssueBootstrapRebuilds(t *testing.T) {
	SetResidentImageWaitCapForTesting(t, time.Minute)
	t.Run("small", func(t *testing.T) { issueBootstrapWriteReplay(t, 360, 24, 36) })
	t.Run("40k", func(t *testing.T) {
		if os.Getenv("FLOW_SCALE_TEST") != "1" || os.Getenv("FLOW_TEST_DATABASE_DRIVER") != "mysql" {
			t.Skip("requires the opt-in MySQL scale database")
		}
		issueBootstrapWriteReplay(t, 40000, 2000, 3000)
	})
}

func TestMetadataLogicalInstalledCandidateCompactsJobInputsOnce(t *testing.T) {
	ctx := t.Context()
	data := domain.Bootstrap{
		ImportJobs:    []domain.ImportJob{{ID: "import", Status: "pending", Rows: []map[string]string{{"title": "input"}}}},
		MigrationJobs: []domain.MigrationJob{{ID: "migration", Status: "pending", Bundle: []byte(`{"input":true}`)}},
	}
	source, err := captureMetadataLogicalSource(ctx, data, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	compact, err := metadataLogicalInstalledCandidate(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	defer compact.Release()
	fields := []string{"importJobs", "migrationJobs"}
	got, err := compact.Select(ctx, MetadataRecordScope{Fields: fields}, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	data.ImportJobs[0].Rows = nil
	data.MigrationJobs[0].Bundle = nil
	if !reflect.DeepEqual(got.ImportJobs, data.ImportJobs) || !reflect.DeepEqual(got.MigrationJobs, data.MigrationJobs) {
		t.Fatal("installed candidate must keep job headers and strip their input bodies")
	}
	installed, err := metadataLogicalInstalledCandidate(ctx, compact)
	if err != nil {
		t.Fatal(err)
	}
	defer installed.Release()
	for _, name := range fields {
		index, _, _ := metadataLogicalField(name)
		before, _ := coldFrameKeyOf(source.fields[index])
		after, keyed := coldFrameKeyOf(compact.fields[index])
		reinstalled, _ := coldFrameKeyOf(installed.fields[index])
		if !keyed || before == after || after != reinstalled {
			t.Errorf("%s: want a new frame only when the input is removed", name)
		}
	}
}

func issueBootstrapWriteReplay(t *testing.T, issueCount, projectCount, documentCount int) {
	t.Helper()
	bootstrapProjectionReadSetup(t)
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace, workspaceID, owner := f.data.Workspace.URLKey, f.data.Workspace.ID, f.data.Viewer
	team := f.data.Teams[0]
	member := bootstrapProjectionReadJoin(t, f, "member", []string{team.ID})
	at := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	const projectID, documentID, keyID, sessionID, notificationID = "replay-project-0", "replay-document-0", "replay-key", "replay-session", "replay-notification"
	const issueID = "replay-issue-1"
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(f.MutateWorkspace(WithColdWork(ctx, "bootstrap replay fixture"), workspace, "test.bootstrap_replay_seed", "", nil, func(data *domain.Bootstrap) error {
		for i := range projectCount {
			data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("replay-project-%d", i), Name: "Replay project", TeamIDs: []string{team.ID},
				Description: strings.Repeat("Project notes. ", 100), CreatedAt: at, UpdatedAt: at})
		}
		data.Projects[0].Resources = []domain.ProjectResource{{ID: "replay-link", ProjectID: projectID, Type: "link", Title: "Replay link", URL: "https://example.test/replay", CreatedAt: at}}
		for i := range documentCount {
			data.Documents = append(data.Documents, domain.Document{ID: fmt.Sprintf("replay-document-%d", i), Title: "Replay document", TeamIDs: []string{team.ID},
				Content: strings.Repeat("Document notes. ", 100), Creator: owner, Restricted: i == 0, Version: 1, CreatedAt: at, UpdatedAt: at})
		}
		data.ProjectUpdates[projectID] = []domain.ProjectUpdate{{ID: "replay-update", ProjectID: projectID, Body: "Original progress note", User: owner, CreatedAt: at}}
		data.Notifications = append(data.Notifications, domain.Notification{ID: notificationID, RecipientID: member.ID, Type: "comment", Title: "Replay notification", CreatedAt: at, UpdatedAt: at})
		data.APIKeys = append(data.APIKeys, domain.APIKey{ID: keyID, CreatorID: member.ID, Scopes: []string{"read"}, TeamRestriction: "all", CreatedAt: at})
		data.AgentSessions = append(data.AgentSessions, domain.AgentSession{ID: sessionID, UserID: member.ID, Title: "Replay conversation", CreatedAt: at, UpdatedAt: at})
		data.ImportJobs = append(data.ImportJobs, domain.ImportJob{ID: "replay-import", UserID: member.ID, Status: "completed", CreatedAt: at, UpdatedAt: at})
		return nil
	}))
	for start := 0; start < issueCount; start += 1000 {
		issues := make([]domain.Issue, min(1000, issueCount-start))
		for i := range issues {
			n := start + i + 1
			issues[i] = domain.Issue{ID: fmt.Sprintf("replay-issue-%d", n), Identifier: fmt.Sprintf("%s-%d", team.Key, n), Number: n,
				Title: "Replay issue", Description: strings.Repeat("Issue notes. ", 20), Team: team, State: f.data.States[0], Creator: owner,
				Version: 1, CreatedAt: at, UpdatedAt: at}
		}
		check(f.ImportIssues(ctx, workspace, issues))
	}
	var storedIssues int
	check(f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_records WHERE workspace_key=?`, workspace).Scan(&storedIssues))
	if storedIssues != issueCount {
		t.Fatalf("stored %d issues, want %d", storedIssues, issueCount)
	}
	scaleCompleteWorkspaceCatalog(t, f, workspace)
	for {
		remaining, err := f.RepairRecordJournal(ctx, workspaceID)
		check(err)
		if !remaining {
			break
		}
	}
	f.db.boundedCatalog.Store(true)
	t.Cleanup(func() { f.db.boundedCatalog.Store(false) })
	view := coldIncrementalReloadedView(t, f, workspace)
	_, token, err := view.createSession(ctx, member)
	check(err)
	sessionHash := tokenHash(token)
	var lastSeen string
	check(view.db.QueryRowContext(ctx, `SELECT last_seen_at FROM auth_sessions WHERE token_hash=?`, sessionHash).Scan(&lastSeen))

	read := func(principal string, resident bool) ([]byte, telemetry.BootstrapImageSample, time.Duration) {
		t.Helper()
		readCtx, trace := telemetry.WithBootstrapImage(ctx)
		if resident {
			readCtx = WithResidentBootstrap(readCtx)
		}
		started := time.Now()
		result, err := view.BeginIssueBootstrapRead(readCtx, workspace, principal, nil)
		check(err)
		defer result.Close()
		if result.Resident() != resident {
			t.Fatalf("resident=%v, want %v (%+v)", result.Resident(), resident, trace.Sample())
		}
		if resident {
			check(result.Prepare(readCtx))
			body := bootstrapProjectionReadEncode(t, result.Data)
			return body, trace.Sample(), time.Since(started)
		}
		var body bytes.Buffer
		check(result.WriteJSON(readCtx, &body))
		return body.Bytes(), trace.Sample(), time.Since(started)
	}
	frames := func() ([]coldFrameKey, copyStamp) {
		source := coldDecodeInstalled(t, view, workspace)
		defer source.Release()
		keys := make([]coldFrameKey, len(source.fields))
		for i, node := range source.fields {
			keys[i], _ = coldFrameKeyOf(node)
		}
		return keys, source.committedStamp()
	}
	previous, _, _ := read(member.ID, true)
	var decodeTimes, requestTimes []time.Duration
	replay := func(name string, changesBody bool, write func()) {
		t.Helper()
		oldFrames, oldStamp := frames()
		write()
		newFrames, newStamp := frames()
		var changed []string
		for i, field := range metadataStructFields(reflect.TypeFor[domain.Bootstrap]()) {
			if oldFrames[i] != newFrames[i] {
				changed = append(changed, field.name)
			}
		}
		actual, sample, elapsed := read(member.ID, true)
		expected, _, _ := read(member.ID, false)
		if !bytes.Equal(actual, expected) {
			t.Fatalf("%s: resident and bounded JSON differ (%d/%d bytes)", name, len(actual), len(expected))
		}
		if equal := bytes.Equal(previous, actual); equal == changesBody {
			t.Errorf("%s: bootstrap JSON changed=%v, want %v", name, !equal, changesBody)
		}
		wantLookup, wantBuild := "hit", "skipped"
		if changesBody {
			wantLookup, wantBuild = "miss", "built"
		}
		if sample.Lookup != wantLookup || sample.Build != wantBuild || (sample.Decode > 0) != changesBody {
			t.Errorf("%s: want lookup=%s build=%s, got %+v", name, wantLookup, wantBuild, sample)
		}
		if sample.Decode > 0 {
			decodeTimes = append(decodeTimes, sample.Decode)
		}
		requestTimes = append(requestTimes, elapsed)
		t.Logf("%s: stamp %d -> %d, frames %v, %s, read+encode %s", name, oldStamp.revision, newStamp.revision, changed, sample.ServerTiming(), elapsed)
		previous = actual
	}
	actorCtx := ContextWithActor(ctx, member)
	owned := func(ctx context.Context) (context.Context, func()) {
		var releases []func()
		return WithMetadataOutputOwner(ctx, func(release func()) bool {
				releases = append(releases, release)
				return true
			}), func() {
				for i := len(releases) - 1; i >= 0; i-- {
					releases[i]()
				}
			}
	}
	replay("session touch", false, func() {
		now := time.Now().UTC().Add(2 * time.Minute)
		view.touchSession(ctx, sessionHash, lastSeen, now)
		var seen string
		check(view.db.QueryRowContext(ctx, `SELECT last_seen_at FROM auth_sessions WHERE token_hash=?`, sessionHash).Scan(&seen))
		if seen != formatStoredTime(now) {
			t.Fatal("session touch did not persist")
		}
	})
	replay("recent visit", false, func() {
		check(view.RecordRecent(ctx, workspaceID, member.ID, "issue", issueID))
	})
	replay("notification read mark", false, func() {
		_, err := view.UpdateNotificationRecord(actorCtx, workspace, member.ID, notificationID, "notification.updated", nil, func(item *domain.Notification) { item.ReadAt = &at })
		check(err)
	})
	replay("issue title and queued collaboration cleanup", false, func() {
		writeCtx, plan := WithPostCommitPlan(actorCtx, "issue.updated")
		plan.Add(PostCommitJob{Kind: PostCommitDiscard, Workspace: workspace, IDs: []string{"replay-old-collaboration"}})
		_, err := view.UpdateIssueRecord(writeCtx, workspace, issueID, nil, IssueMutationScope{}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
			issue.Title = "Edited title"
			return nil
		})
		check(err)
	})
	replay("collaboration cleanup", false, func() {
		job, err := view.ClaimPostCommitJob(ctx, time.Now(), time.Minute)
		check(err)
		if job.Kind != PostCommitDiscard || job.Workspace != workspace {
			t.Fatal("did not claim the replay's cleanup job")
		}
		check(view.FinishCollaborationJob(ctx, job))
	})
	const createdID = "replay-created-issue"
	replay("issue creation and queued triage", false, func() {
		writeCtx, release := owned(actorCtx)
		defer release()
		writeCtx, plan := WithPostCommitPlan(WithIssueRecordMutations(writeCtx), "issue.created")
		input := domain.IssueCreateInput{Title: "New replay issue", TeamID: team.ID}
		check(view.MutateWorkspaceWithAggregate(writeCtx, workspace, "issue.created", input, func(data *domain.Bootstrap) (string, error) {
			number := data.NextIssueNumber
			data.Issues = append(data.Issues, domain.Issue{ID: createdID, Number: number, Identifier: fmt.Sprintf("%s-%d", team.Key, number),
				Title: input.Title, Team: team, State: f.data.States[0], Creator: member, Version: 1, CreatedAt: at, UpdatedAt: at})
			data.NextIssueNumber++
			plan.Add(PostCommitJob{Kind: PostCommitTriage, Workspace: workspace, Subject: createdID, UserID: member.ID})
			return createdID, nil
		}))
	})
	replay("post-commit triage result", false, func() {
		job, err := view.ClaimPostCommitJob(ctx, time.Now(), time.Minute)
		check(err)
		if job.Kind != PostCommitTriage || job.Workspace != workspace || job.Subject != createdID {
			t.Fatal("did not claim the replay's triage job")
		}
		const event = "issue.suggestions_generated"
		writeCtx, release := owned(actorCtx)
		defer release()
		writeCtx = WithPostCommitCompletion(writeCtx, event, job)
		writeCtx = ContextWithIssueSuggestionWrite(WithIssueRecordMutations(writeCtx, createdID), IssueSuggestionWrite{})
		check(view.MutateWorkspace(writeCtx, workspace, event, createdID, nil, func(data *domain.Bootstrap) error {
			data.Issues[0].SuggestionsGeneratedAt = &at
			data.IssueSuggestions = append(data.IssueSuggestions, domain.IssueSuggestion{ID: "replay-triage", IssueID: createdID, Type: "team", State: "active",
				SuggestedTeamID: team.ID, CreatedAt: at, UpdatedAt: at, StateChangedAt: at})
			return nil
		}))
	})
	// The development projection can return suggestions even without inline
	// issues. It must see this write even if the authenticated read reused its image.
	development, _, _ := read("", true)
	boundedDevelopment, _, _ := read("", false)
	if !bytes.Equal(development, boundedDevelopment) || !bytes.Contains(development, []byte(`"id":"replay-triage"`)) {
		t.Fatal("development bootstrap did not include the committed suggestion")
	}
	for i := range 3 {
		replay(fmt.Sprintf("project update reaction %d", i+1), false, func() {
			writeCtx := WithMetadataFields(WithColdWork(ctx, "bootstrap-replay"), "projectUpdates")
			check(view.MutateWorkspace(writeCtx, workspace, "project.update_reaction_toggled", projectID, nil, func(data *domain.Bootstrap) error {
				if i%2 == 0 {
					data.ProjectUpdates[projectID][0].Reactions = map[string][]string{"+1": {owner.ID}}
				} else {
					delete(data.ProjectUpdates[projectID][0].Reactions, "+1")
				}
				return nil
			}))
		})
	}
	replay("API key use", true, func() {
		check(view.writeAPIKeyUse(ctx, apiKeyUse{workspace: workspace, keyID: keyID, at: at.Add(time.Hour)}))
	})
	replay("agent conversation read mark", true, func() {
		check(view.MarkAgentSessionRead(WithColdWork(actorCtx, "bootstrap-replay"), workspace, sessionID, func(data *domain.Bootstrap) error {
			data.AgentSessions[0].LastReadAt = &at
			return nil
		}))
	})
	replay("team document creation", true, func() {
		writeCtx, release := owned(actorCtx)
		defer release()
		check(view.CreatePortfolioDocument(writeCtx, workspace, PortfolioDocumentCreate{}, nil, func(data *domain.Bootstrap) (string, error) {
			const id = "replay-team-document"
			data.Documents = append(data.Documents, domain.Document{ID: id, Title: "Team document", TeamIDs: []string{team.ID},
				Creator: member, Version: 1, CreatedAt: at, UpdatedAt: at})
			return id, nil
		}))
	})
	for _, pin := range []bool{true, false} {
		replay(fmt.Sprintf("project resource pin=%v", pin), true, func() {
			scope := MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: projectID}}}
			check(view.MutateWorkspaceScoped(WithScopedSelectionWrite(actorCtx), workspace, "project.resource_updated", projectID, nil, scope, func(data *domain.Bootstrap) error {
				ids := []string{}
				if pin {
					ids = append(ids, team.ID)
				}
				data.Projects[0].Resources[0].PinnedTeamIDs = ids
				return nil
			}))
		})
	}
	replay("save view", true, func() {
		writeCtx, release := owned(actorCtx)
		defer release()
		check(view.MutateSavedViewRecords(writeCtx, workspace, "view.created", "", domain.SavedViewMutationInput{}, nil, func(data *domain.Bootstrap) (string, error) {
			const id = "replay-view"
			data.SavedViews = append(data.SavedViews, domain.SavedView{ID: id, Name: "Replay view", Resource: "issues", Scope: "workspace"})
			return id, nil
		}))
	})
	replay("project rename", true, func() {
		scope := MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: projectID}}}
		check(view.MutateWorkspaceScoped(WithScopedSelectionWrite(ctx), workspace, "project.updated", projectID, nil, scope, func(data *domain.Bootstrap) error {
			data.Projects[0].Name = "Renamed replay project"
			return nil
		}))
	})
	permission := func(granted bool) {
		scope := MetadataRecordScope{Write: []RecordKey{{Kind: "documents", ID: documentID}}}
		check(view.MutateWorkspaceScoped(WithScopedSelectionWrite(ctx), workspace, "document.permissions_updated", documentID, nil, scope, func(data *domain.Bootstrap) error {
			doc := &data.Documents[0]
			if granted {
				doc.Permissions = append(doc.Permissions, domain.DocumentPermission{ID: "replay-grant", DocumentID: documentID, SubjectType: "user", SubjectID: member.ID, Role: "viewer", CreatedAt: at, UpdatedAt: at})
			} else {
				doc.Permissions = slices.DeleteFunc(doc.Permissions, func(p domain.DocumentPermission) bool { return p.ID == "replay-grant" })
			}
			return nil
		}))
	}
	replay("document grant", true, func() { permission(true) })
	if !bytes.Contains(previous, []byte(`"id":"`+documentID+`"`)) {
		t.Fatal("explicitly shared document missing")
	}
	replay("document revoke", true, func() { permission(false) })
	if bytes.Contains(previous, []byte(`"id":"`+documentID+`"`)) {
		t.Fatal("document remained visible after revocation")
	}
	queued, err := view.BeginIssueBootstrapRead(WithResidentBootstrap(ctx), workspace, member.ID, nil)
	check(err)
	defer queued.Close()
	check(view.SuspendMember(ctx, workspaceID, member.ID))
	if err := queued.Prepare(ctx); !errors.Is(err, ErrAccessChanged) {
		t.Fatalf("held resident read survived suspension: %v", err)
	}
	if denied, err := view.BeginIssueBootstrapRead(WithResidentBootstrap(ctx), workspace, member.ID, nil); !errors.Is(err, ErrAuthForbidden) {
		denied.Close()
		t.Fatalf("fresh resident read survived suspension: %v", err)
	}
	replayPercentiles := func(samples []time.Duration) string {
		if len(samples) == 0 {
			return "none"
		}
		slices.Sort(samples)
		return fmt.Sprintf("%s/%s/%s", samples[(len(samples)-1)/2], samples[(95*len(samples)+99)/100-1], samples[len(samples)-1])
	}
	t.Logf("%d issues: rebuilds=%d/%d decode p50/p95/max=%s read+encode p50/p95/max=%s", issueCount, len(decodeTimes), len(requestTimes), replayPercentiles(decodeTimes), replayPercentiles(requestTimes))
}
