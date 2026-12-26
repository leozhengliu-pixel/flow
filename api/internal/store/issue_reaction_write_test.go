package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

type issueReactionWriteCapture struct {
	Viewer       domain.User
	Via          *domain.ActorBot
	Role         string
	Saved        domain.Issue
	BeforeLabels []domain.IssueLabel
}

type issueReactionWriteOutcome struct {
	Business                   discussionWriterBusiness
	Metadata                   legacyActorWriteMetadata
	Indexes                    map[string][][]any
	Installed                  domain.Bootstrap
	InstalledVia               *domain.ActorBot
	InstalledImportJobs        []domain.ImportJob
	InstalledMigrationJobs     []domain.MigrationJob
	Events, Webhooks, Realtime []any
	Callback                   []issueReactionWriteCapture
	Updated                    domain.Issue
	Input                      domain.ReactionInput
	ErrorType, ErrorText       string
	Calls                      int
}

const reactionLabelID = "sw116-label"
const staleReactionLabelCount = 99

func issueReactionWriteSeed(t *testing.T, f scaleFixture, issue domain.Issue, at time.Time, mode string) domain.Bootstrap {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	issue.Labels = []domain.IssueLabel{{ID: reactionLabelID, Name: "Reaction count alias", Scope: issue.Team.ID}}
	issue.Reactions = nil
	switch mode {
	case "empty-map":
		issue.Reactions = map[string][]string{}
	case "nil-list":
		issue.Reactions = map[string][]string{"like": nil, "untouched": {}}
	case "empty-list":
		issue.Reactions = map[string][]string{"like": {}, "untouched": nil}
	case "remove-all":
		issue.Reactions = map[string][]string{"like": {f.data.Viewer.ID, f.data.Viewer.ID}, "untouched": {"other"}}
	case "remove-mixed":
		issue.Reactions = map[string][]string{"like": {f.data.Viewer.ID, "other", f.data.Viewer.ID, "other"}, "untouched": nil}
	case "append-duplicates":
		issue.Reactions = map[string][]string{"like": {"other", "other"}, "untouched": {}}
	}
	discussionWriterSeed(t, f, issue, at)
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.sw116_seed", "", nil, func(data *domain.Bootstrap) error {
		if !slices.ContainsFunc(data.Labels, func(label domain.IssueLabel) bool { return label.ID == reactionLabelID }) {
			data.Labels = append(data.Labels, issue.Labels[0])
		}
		data.Issues = slices.DeleteFunc(data.Issues, func(value domain.Issue) bool { return value.ID == "sw116-sibling" })
		sibling := issue
		sibling.ID, sibling.Identifier, sibling.Number = "sw116-sibling", "P21-116", 116
		sibling.Title, sibling.Labels, sibling.Reactions = "Untouched progress sibling", nil, nil
		if mode == "nested-aggregate" {
			// An earlier issue's nested creator wins the generic aggregate walk.
			// The issue-record topology only loads the target, so it has a
			// different literal entity and is compared independently below.
			sibling.Creator = domain.User{ID: issue.ID, Name: "Nested aggregate before target", Active: true}
		}
		data.Issues = append([]domain.Issue{sibling}, data.Issues...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE issue_records SET collection_order=-116 WHERE workspace_key=? AND id=?`, workspace, "sw116-sibling"); err != nil {
		t.Fatal(err)
	}
	native, found := f.WorkspaceMetadata(workspace)
	if !found {
		t.Fatal("reaction fixture metadata missing")
	}
	for index := range native.Labels {
		if native.Labels[index].ID == reactionLabelID {
			native.Labels[index].IssueCount = staleReactionLabelCount
		}
	}
	for index := range native.Projects {
		if native.Projects[index].ID != "p21-project" {
			continue
		}
		native.Projects[index].IssueCountHistory = nil
		native.Projects[index].ScopeHistory = nil
		native.Projects[index].CompletedScopeHistory = nil
		native.Projects[index].InProgressScopeHistory = nil
		native.Projects[index].ProgressHistory = nil
		if mode == "stale-progress" {
			native.Projects[index].IssueCount = 2
			native.Projects[index].ProgressHistory = []domain.ProjectProgressHistoryPoint{{Date: at, Value: 91, ScopeCount: 91}}
		}
	}
	if mode == "warm-import-inputs" {
		native.ImportJobs = append(native.ImportJobs, domain.ImportJob{
			ID: "sw116-import", UserID: f.data.Viewer.ID, Status: "pending",
			Rows:      []map[string]string{{"title": "Keep uploaded source out of installed metadata"}},
			CreatedAt: at, UpdatedAt: at,
		})
		native.MigrationJobs = append(native.MigrationJobs, domain.MigrationJob{
			ID: "sw116-migration", UserID: f.data.Viewer.ID, Status: "pending",
			Bundle:    json.RawMessage(`{"version":1,"source":"flow","issues":[]}`),
			CreatedAt: at, UpdatedAt: at,
		})
	}
	// Seed stale display counts without running another count-refresh pass.
	// They are a legal installed metadata state and expose shallow aliases.
	writeFullMetadata(t, f.SQLiteStore, workspace, native)
	native.Issues, native.Activities, native.Comments = nil, nil, nil
	native.Notifications, native.NotificationDeliveries = nil, nil
	if mode == "native-duplicates" {
		var err error
		native.Issues, err = f.readIssueRecords(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		for index := range native.Issues {
			if native.Issues[index].ID == issue.ID {
				duplicate := native.Issues[index]
				duplicate.Labels = slices.Clone(duplicate.Labels)
				native.Issues = slices.Insert(native.Issues, index+1, duplicate)
				break
			}
		}
	}
	return native
}

func TestIssueReactionWriterGolden(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		for _, reload := range []bool{false, true} {
			for _, mode := range []string{
				"nil-map", "empty-map", "nil-list", "empty-list", "remove-all", "remove-mixed",
				"append-duplicates", "emoji-space", "nested-aggregate", "stale-progress",
				"native-duplicates", "warm-import-inputs", "retry", "cancel-before", "cancel-callback", "cancel-persist", "callback-error",
			} {
				// Record-backed reloads intentionally do not retain native
				// duplicate issue occurrences. Prove that warm source separately.
				if reload && mode == "native-duplicates" {
					continue
				}
				t.Run(fmt.Sprintf("scoped=%t/reload=%t/%s", scoped, reload, mode), func(t *testing.T) {
					f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Reaction progress"}}, nil)
					workspace := f.data.Workspace.URLKey
					metadata, found := f.WorkspaceMetadata(workspace)
					if !found {
						t.Fatal("reaction metadata reset missing")
					}
					metadata = withStoredProjectProgress(t, f.SQLiteStore, workspace, metadata)
					at := time.Date(2026, 11, 15, 2, 3, 4, 567, time.UTC)
					if metadata.UserSettings == nil {
						metadata.UserSettings = map[string]domain.UserSettings{}
					}
					if metadata.NotificationPreferences == nil {
						metadata.NotificationPreferences = map[string]domain.NotificationPreferences{}
					}
					for _, user := range metadata.Users {
						if _, found := metadata.UserSettings[user.ID]; !found {
							settings := defaultUserSettings(user.ID)
							settings.UpdatedAt = at
							metadata.UserSettings[user.ID] = settings
						}
						if _, found := metadata.NotificationPreferences[user.ID]; !found {
							preferences := defaultNotificationPreferences(user.ID)
							preferences.UpdatedAt = at
							metadata.NotificationPreferences[user.ID] = preferences
						}
					}
					actor := ownedActor(f.data.Viewer)
					actor.Via = &domain.ActorBot{ID: "sw116-request-app", Name: "Reaction request attribution", Type: domain.ActorBotTypeOAuthApplication}
					writeFullMetadata(t, f.SQLiteStore, workspace, cloneBootstrap(metadata))
					native := issueReactionWriteSeed(t, f, issue, at, mode)
					repo := scaleIssuePersistenceView(t, f, true, reload)
					if !reload && (mode == "native-duplicates" || mode == "warm-import-inputs" || mode == "stale-progress") {
						stamp, err := readMetadataStamp(t.Context(), f.db, workspace)
						if err != nil {
							t.Fatal(err)
						}
						if mode == "native-duplicates" {
							duplicates := 0
							for _, value := range native.Issues {
								if value.ID == issue.ID && value.Version == issue.Version {
									duplicates++
								}
							}
							if duplicates != 2 {
								t.Fatal("native duplicate fixture lost an original occurrence", duplicates)
							}
						}
						source, err := captureMetadataLogicalSource(t.Context(), native, stamp)
						if err != nil {
							t.Fatal(err)
						}
						repo.installMetadataLogicalSource(workspace, source)
					}
					directoryCount := func(data domain.Bootstrap) int {
						t.Helper()
						for _, label := range data.Labels {
							if label.ID == reactionLabelID {
								return label.IssueCount
							}
						}
						t.Fatal("missing reaction directory label")
						return -1
					}
					beforeCount := directoryCount(legacyDiscussionWriteInstalled(t, repo, workspace))
					stamp, err := readMetadataStamp(t.Context(), repo.db, workspace)
					if err != nil {
						t.Fatal(err)
					}
					behind := repo.installedGenerationBehind(workspace, stamp)
					before := businessRows(t, repo, workspace, issue.ID)
					beforeMetadata := metadataImage(t, repo.db, workspace)
					beforeIndexes := legacyDiscussionWriteIndexes(t, repo, workspace)
					prior := eventIDs(t, repo, workspace)
					ctx := ContextWithActor(t.Context(), actor)
					if scoped {
						ctx = WithIssueRecordMutations(ctx, issue.ID)
					}
					if IsIssueDiscussionMutation(ctx) || UsesIssueRecordMutations(ctx) != scoped {
						t.Fatal("reaction fixture changed callback topology")
					}
					owner, err := repo.BeginMetadataJSONRead(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer owner.Close()
					ctx = owner.Context(ctx)
					outerWork := repo.MetadataWorkUsedForTesting()
					head, err := repo.WorkspaceChangeHead(t.Context(), workspace)
					if err != nil {
						t.Fatal(err)
					}
					ctx, cancel := context.WithCancel(ctx)
					defer cancel()
					if mode == "cancel-before" {
						cancel()
					}
					got := issueReactionWriteOutcome{}
					var hooks []domain.DomainEvent
					var realtime []domain.RealtimeEvent
					var captured []*domain.Bootstrap
					checkOwner := func() {
						t.Helper()
						if repo.MetadataWorkUsedForTesting() <= outerWork {
							t.Error("reaction publication lost callback output ownership")
						}
					}
					repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
						checkOwner()
						hooks = append(hooks, event)
						got.Webhooks = append(got.Webhooks, []any{event.Type, event.AggregateID, event.ActorID, event.Payload, event.PreviousValues, event.Snapshot})
					})
					repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
						checkOwner()
						realtime = append(realtime, event)
						got.Realtime = append(got.Realtime, []any{event.Type, event.AggregateID, event.ActorID, event.ClientID, event.Payload})
					})
					input := domain.ReactionInput{Emoji: "like"}
					if mode == "emoji-space" {
						input.Emoji = " like "
					}
					persistCancelled := false
					var statements atomic.Int64
					var observing atomic.Bool
					observing.Store(true)
					mutationCtx := WithSQLStatementObserver(ctx, func(query string) {
						if observing.Load() {
							statements.Add(1)
							if mode == "cancel-persist" && strings.Contains(strings.ToLower(query), "insert into domain_events") {
								persistCancelled = true
								cancel()
							}
						}
					})
					// This is toggleIssueReaction's callback, with only its
					// wall clock fixed so all persisted business fields
					// and the captured shallow result compare exactly.
					err = repo.MutateWorkspace(mutationCtx, workspace, "issue.reaction_toggled", issue.ID, &input, func(data *domain.Bootstrap) error {
						got.Calls++
						captured = append(captured, data)
						index := slices.IndexFunc(data.Issues, func(value domain.Issue) bool { return value.ID == issue.ID })
						if index < 0 {
							t.Fatal("reaction callback lost target issue")
						}
						target := &data.Issues[index]
						if target.Reactions == nil {
							target.Reactions = map[string][]string{}
						}
						users := target.Reactions[input.Emoji]
						added := !slices.Contains(users, data.Viewer.ID)
						input.Added = &added
						if !added {
							users = slices.DeleteFunc(users, func(value string) bool { return value == data.Viewer.ID })
						} else {
							users = append(users, data.Viewer.ID)
						}
						if len(users) == 0 {
							delete(target.Reactions, input.Emoji)
						} else {
							target.Reactions[input.Emoji] = users
						}
						target.Version++
						target.UpdatedAt = at.Add(time.Hour)
						got.Updated = *target
						capture := issueReactionWriteCapture{
							Viewer: data.Viewer, Via: data.Viewer.Via, Role: data.ViewerRole,
							Saved: *target, BeforeLabels: slices.Clone(target.Labels),
						}
						// The real handler selects only the first issueByID
						// match. The bounded callback may prune later native
						// duplicates; the immutable image, count pass, SQL,
						// and installed metadata must still preserve their
						// literal effects, compared outside this callback.
						got.Callback = append(got.Callback, capture)
						if mode == "retry" && got.Calls == 1 {
							return ErrConcurrentWrite
						}
						if mode == "cancel-callback" {
							cancel()
						}
						if mode == "callback-error" {
							return ErrIssueQuery
						}
						return nil
					})
					observing.Store(false)
					repo.SetWebhookSink(nil)
					repo.SetRealtimeSink(nil)
					if err != nil {
						got.ErrorType, got.ErrorText = fmt.Sprintf("%T", err), err.Error()
					}
					warmConflict := scoped && !reload && mode == "warm-import-inputs"
					failed := mode == "cancel-before" || mode == "cancel-callback" || mode == "cancel-persist" || mode == "callback-error" || warmConflict
					wantCalls, wantEvents := 1, 1
					if mode == "cancel-before" {
						wantCalls = 0
					}
					if mode == "retry" {
						wantCalls = 2
					}
					if warmConflict {
						wantCalls = fullMutationAttempts
					}
					if failed {
						wantEvents = 0
					}
					if failed && err == nil || !failed && err != nil {
						keys, _ := conflictedMetadataKeys(err)
						t.Fatal("reaction success/error changed", got.Calls, fmt.Sprintf("%T", err), keys, err)
					}
					if mode == "callback-error" && !errors.Is(err, ErrIssueQuery) ||
						(mode == "cancel-callback" || mode == "cancel-persist") && !errors.Is(err, context.Canceled) {
						t.Fatal("reaction callback/cancellation error changed", err)
					}
					if warmConflict {
						keys, ok := conflictedMetadataKeys(err)
						if !ok || !reflect.DeepEqual(keys, []metadataRecordKey{{"importJobs", "sw116-import"}}) {
							t.Fatal("scoped warm import conflict changed", keys, err)
						}
					}
					if mode == "cancel-persist" && !persistCancelled {
						t.Fatal("reaction cancellation never reached event persistence")
					}
					got.Business = businessRows(t, repo, workspace, issue.ID)
					got.Metadata = metadataImage(t, repo.db, workspace)
					got.Indexes = legacyDiscussionWriteIndexes(t, repo, workspace)
					got.Installed = legacyDiscussionWriteInstalled(t, repo, workspace)
					got.InstalledVia = got.Installed.Viewer.Via
					if mode == "warm-import-inputs" {
						source, err := repo.retainMetadataLogicalSource(t.Context(), workspace)
						if err != nil {
							t.Fatal(err)
						}
						imports, err := source.Select(t.Context(), MetadataRecordScope{Fields: []string{"importJobs", "migrationJobs"}}, 64<<20)
						source.Release()
						if err != nil {
							t.Fatal(err)
						}
						got.InstalledImportJobs, got.InstalledMigrationJobs = imports.ImportJobs, imports.MigrationJobs
						if len(imports.ImportJobs) == 0 || len(imports.MigrationJobs) == 0 {
							t.Fatal("reaction discarded import or migration job metadata")
						}
					}
					got.Events = newEvents(t, repo, workspace, prior)
					if got.Calls != wantCalls || len(got.Events) != wantEvents || len(got.Webhooks) != wantEvents || len(got.Realtime) != wantEvents {
						t.Fatal("reaction callback/publication count changed", got.Calls, len(got.Events), len(got.Webhooks), len(got.Realtime))
					}
					var progressJobs int
					if err := repo.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind='project_progress'`, workspace).Scan(&progressJobs); err != nil {
						t.Fatal(err)
					}
					wantProgress := 0
					if scoped && !failed && mode != "stale-progress" {
						wantProgress = 1
					}
					if progressJobs != wantProgress {
						t.Fatalf("queued progress jobs=%d want %d", progressJobs, wantProgress)
					}
					if failed {
						if !reflect.DeepEqual(got.Business, before) || !reflect.DeepEqual(got.Metadata, beforeMetadata) || !reflect.DeepEqual(got.Indexes, beforeIndexes) {
							t.Fatal("failed reaction changed business, metadata, or index rows")
						}
						// The route discards its result on error. Observe
						// failed callback labels at their real last use,
						// inside the callback, before the count pass.
						got.Updated = domain.Issue{}
						for index := range got.Callback {
							got.Callback[index].Saved.Labels = slices.Clone(got.Callback[index].BeforeLabels)
						}
					} else {
						checkDiscussionWriterCommit(t, repo, workspace, head, hooks, realtime, "issue.reaction_toggled", issue.ID, actor.ID, []string{"issue.reaction_toggled"})
						if !reflect.DeepEqual(discussionWriterJSON(t, got.Events), discussionWriterJSON(t, []any{[]any{"issue.reaction_toggled", issue.ID, input, hooks[0].PreviousValues}})) {
							t.Fatal("reaction SQL event lost the toggle or previous values")
						}
						// The scoped writer leaves the seeded display count alone.
						// The full writer persists a delta against its installed source.
						wantStored, wantInstalled := staleReactionLabelCount, beforeCount
						if scoped {
							last := got.Callback[len(got.Callback)-1]
							if len(last.BeforeLabels) != 1 || last.BeforeLabels[0].IssueCount != 0 {
								t.Fatal("unexpected scoped reaction label", last.BeforeLabels)
							}
						} else {
							count := 1
							if mode == "native-duplicates" {
								count = 2
							}
							if got := directoryCount(*captured[len(captured)-1]); got != count {
								t.Fatalf("reaction callback directory count = %d, want %d", got, count)
							}
							if beforeCount != count {
								wantStored = count
							}
							wantInstalled = count
						}
						// A write from an older generation reloads metadata from SQL.
						// Only projects and initiatives contribute before issue hydration.
						if behind {
							wantInstalled = 0
						}
						if installed := directoryCount(got.Installed); installed != wantInstalled {
							t.Fatalf("installed reaction label count = %d, want %d (behind=%t)", installed, wantInstalled, behind)
						}
						refs, err := repo.readIssueReferences(t.Context(), workspace, []string{reactionLabelID})
						if err != nil || refs.labels[reactionLabelID].IssueCount != wantStored {
							t.Fatalf("stored reaction label count = %d, want %d, error %v", refs.labels[reactionLabelID].IssueCount, wantStored, err)
						}
						counts, err := repo.VisibleLabelIssueCounts(t.Context(), workspace, nil, nil)
						if err != nil || counts[reactionLabelID] != 1 {
							t.Fatalf("SQL reaction directory count = %d, want 1, error %v", counts[reactionLabelID], err)
						}
						// Metadata alone omits issue rows on reload. The hydrated
						// directory counts the single persisted issue in both views.
						checkDirectory := func(path string, view *SQLiteStore) {
							t.Helper()
							data, ok := view.BootstrapForContext(t.Context(), workspace)
							if !ok {
								t.Fatalf("%s reaction directory missing", path)
							}
							if count := directoryCount(data); count != 1 {
								t.Fatalf("%s reaction directory count = %d, want 1", path, count)
							}
						}
						checkDirectory("installed", repo)
						checkDirectory("reloaded", coldIncrementalReloadedView(t, f, workspace))
						if got.Updated.Version != issue.Version+1 || len(got.Updated.Labels) != 1 || got.Updated.Labels[0].ID != reactionLabelID || got.Updated.Labels[0].IssueCount != 0 {
							t.Fatal("unexpected reaction version or label", got.Updated.Version, got.Updated.Labels)
						}
						var persisted domain.Issue
						if err := json.Unmarshal(got.Business.Issue, &persisted); err != nil {
							t.Fatal(err)
						}
						if len(persisted.Labels) != 1 || persisted.Labels[0].ID != reactionLabelID || persisted.Labels[0].IssueCount != 0 {
							t.Fatal("unexpected stored issue labels", persisted.Labels)
						}
						if persisted.Version != issue.Version+1 || !persisted.UpdatedAt.Equal(at.Add(time.Hour)) || !reflect.DeepEqual(persisted.Reactions, got.Updated.Reactions) {
							t.Fatal("reaction row lost exact version/clock/reactions")
						}
						wantAdded := mode != "remove-all" && mode != "remove-mixed"
						if input.Added == nil || *input.Added != wantAdded || input.CommentID != "" {
							t.Fatal("reaction input lost add/remove decision")
						}
						if mode == "nested-aggregate" {
							realtime := got.Realtime[0].([]any)
							var envelope struct {
								Entity map[string]any `json:"entity"`
							}
							if err := json.Unmarshal(realtime[4].(json.RawMessage), &envelope); err != nil {
								t.Fatal(err)
							}
							_, hasVersion := envelope.Entity["version"]
							if hasVersion != scoped || !scoped && envelope.Entity["name"] != "Nested aggregate before target" {
								t.Fatal("reaction nested aggregate precedence changed", scoped, envelope.Entity)
							}
						}
						if scoped && len(got.Webhooks[0].([]any)[4].(json.RawMessage)) != 0 {
							t.Fatal("issue-record reaction added ordinary PreviousValues")
						}
						if wantProgress == 1 {
							pending := documentPointStoredProject(t, f, "p21-project")
							if len(pending.ProgressHistory) != 0 {
								t.Fatal("reaction wrote progress in the foreground")
							}
							runProjectProgressFixture(t, repo, workspace)
						}
						// The installed image omits progress histories; the
						// rebuild is checked on the stored project row.
						stored := scaleIssueStoredProjects(t, scaleIssuePhysical(t, repo, workspace, "projects"))
						project := slices.IndexFunc(stored, func(value domain.Project) bool { return value.ID == "p21-project" })
						if project < 0 || len(stored[project].ProgressHistory) == 0 {
							t.Fatal("reaction lost its project progress side effect")
						}
						if mode == "stale-progress" {
							stale := stored[project].ProgressHistory[0].Value == 91
							if stale != scoped {
								t.Fatal("reaction changed full/scoped progress rebuild topology")
							}
							assertInstalledProjectIssueCount(t, got.Installed, "p21-project", 2)
						}
					}
					got.Input = input
					if got.Calls > 0 {
						if repo.MetadataWorkUsedForTesting() <= outerWork {
							t.Fatal("reaction callback output lost owner before caller last use")
						}
						for index, data := range captured {
							// The ordinary writer drops a lost attempt before its retry.
							lost := !scoped && index < len(captured)-1
							if reflect.DeepEqual(*data, domain.Bootstrap{}) != lost {
								t.Fatal("reaction callback released at the wrong time", index, lost)
							}
						}
						if err := owner.ReserveEncoding(t.Context(), []any{got.Updated, got.Callback}); err != nil {
							t.Fatal(err)
						}
					}
					if _, err := json.Marshal(got.Callback); err != nil {
						t.Fatal(err)
					}
					owner.Close()
					owner.Close()
					for _, data := range captured {
						if !reflect.DeepEqual(*data, domain.Bootstrap{}) {
							t.Fatal("reaction callback survived owner release")
						}
					}
					if repo.MetadataWorkUsedForTesting() != 0 || repo.WorkspaceMetadataDecodes() != 0 {
						t.Fatal("reaction writer leaked work or hydrated whole metadata")
					}
					t.Logf("scoped=%t reload=%t operation=%s writer_SQL=%d", scoped, reload, mode, statements.Load())
				})
			}
		}
	}
}

func assertInstalledProjectIssueCount(t *testing.T, installed domain.Bootstrap, id string, want int) {
	t.Helper()
	for _, project := range installed.Projects {
		if project.ID == id {
			if project.IssueCount != want {
				t.Fatalf("installed project %s issue count = %d, want %d", id, project.IssueCount, want)
			}
			return
		}
	}
	t.Fatalf("missing installed project %s", id)
}
