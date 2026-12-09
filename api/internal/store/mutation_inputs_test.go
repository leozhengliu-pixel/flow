package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

func mutationInputsScaleStore(t *testing.T) *SQLiteStore {
	t.Helper()
	repo, _ := scaleOwnedStore(t)
	return repo
}

func scaleHash(t *testing.T, data domain.Bootstrap) [32]byte {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(raw)
}

func TestScaleMetadataCallbackFields(t *testing.T) {
	identity := domain.Bootstrap{
		Workspace:       domain.Workspace{ID: "workspace", URLKey: "key"},
		Viewer:          domain.User{ID: "viewer", AppScopes: []string{"write"}},
		ViewerRole:      "member",
		NextIssueNumber: 567,
	}
	data := identity
	data.Teams = []domain.Team{{ID: "team"}}
	data.Settings = map[string]any{"nested": map[string]any{"list": []any{"value"}}}
	data.SLARules = []domain.SLARule{{ID: "rule", TeamIDs: []string{"team"}}}
	data.CommentActions = []domain.CommentAction{{ID: "action", IssueID: "issue"}}
	data.Projects = []domain.Project{{ID: "unselected-project"}}
	data.Issues = []domain.Issue{{ID: "sql-backed-issue"}}
	settings := identity
	settings.Settings = data.Settings
	issue, discussion := settings, settings
	issue.Teams, issue.SLARules = data.Teams, data.SLARules
	discussion.Teams, discussion.CommentActions = data.Teams, data.CommentActions
	for _, tc := range []struct {
		name   string
		fields []string
		want   domain.Bootstrap
	}{
		{"identity", nil, identity},
		{"settings", []string{"settings"}, settings},
		{"issue", issueRecordCallbackFields(domain.IssueUpdateInput{}), issue},
		{"discussion", discussionCallbackFields, discussion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := metadataFieldSnapshot(data, tc.fields)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("callback input differs from fixture: %#v", got)
			}
			assertNoSharedReferences(t, "metadata", reflect.ValueOf(tc.want), reflect.ValueOf(got))
		})
	}
}

func TestScaleActorAttributionIsOwned(t *testing.T) {
	actor := domain.User{ID: "actor", AppScopes: []string{"write"}, Via: &domain.ActorBot{}}
	owned := mutationInputActor(actor)
	if !reflect.DeepEqual(owned, actor) || owned.Via == actor.Via {
		t.Fatal("request attribution was dropped or shared")
	}
	owned.AppScopes[0] = "changed"
	if actor.AppScopes[0] != "write" {
		t.Fatal("actor scopes were shared")
	}
}

func TestScaleTeamsRetainLegacyInputs(t *testing.T) {
	data := bulkBootstrap(3)
	for _, event := range []string{"team.updated", "team.created", "team.settings_updated"} {
		input, fields := teamCallbackInput(data, event, nil)
		if len(fields) != 0 || &input.Teams[0] != &data.Teams[0] || reflect.ValueOf(input.TeamSettings).Pointer() != reflect.ValueOf(data.TeamSettings).Pointer() {
			t.Fatalf("%s allocated a team callback input", event)
		}
	}
}

func TestScaleCallbacksOwnSnapshots(t *testing.T) {
	repo := mutationInputsScaleStore(t)
	fixture := repo.Bootstrap()
	key, issue := fixture.Workspace.URLKey, fixture.Issues[0]
	abort := errors.New("callback abort")
	for _, kind := range []string{"issue", "issueFallback", "comment", "legacyDiscussion"} {
		t.Run(kind, func(t *testing.T) {
			stored, _ := repo.storedWorkspace(key)
			hash := scaleHash(t, stored)
			before := dumpWorkspaceMetadata(t, repo, key)
			head := scaleHead(t, scaleFixture{repo, fixture})
			check := func(data *domain.Bootstrap) error {
				if len(data.Teams) == 0 || data.Teams[0].ID != issue.Team.ID || len(data.Users) == 0 ||
					len(data.Projects) != 1 || data.Projects[0].ID != issue.Project.ID {
					t.Fatal("callback did not load the selected team, actors and project")
				}
				source, input := reflect.ValueOf(stored), reflect.ValueOf(*data)
				for _, field := range persistedMetadataFields() {
					if original, selected := source.Field(field.index), input.Field(field.index); reflect.DeepEqual(original.Interface(), selected.Interface()) {
						assertNoSharedReferences(t, field.name, source.Field(field.index), input.Field(field.index))
					}
				}
				// A concurrent reader retains the committed copy while the callback
				// mutates its own nested containers. The race run checks both sides.
				read := make(chan [32]byte, 1)
				go func() { read <- scaleHash(t, stored) }()
				data.Teams[0].Name = "uncommitted"
				data.TeamSettings[data.Teams[0].ID] = domain.TeamSettings{TeamID: "uncommitted"}
				data.Users[0].Name = "uncommitted"
				data.Projects[0].Name = "uncommitted"
				if len(data.Projects[0].MemberIDs) != 0 {
					data.Projects[0].MemberIDs[0] = "uncommitted"
				}
				if got := <-read; got != hash || scaleHash(t, stored) != hash {
					t.Fatal("callback changed the committed snapshot")
				}
				return abort
			}
			ctx := scaleResourceOutputContext(t)
			var err error
			switch kind {
			case "issue", "issueFallback":
				var payload any = domain.IssueUpdateInput{}
				if kind == "issueFallback" {
					payload = map[string]string{"automation": "test"}
				}
				_, err = repo.UpdateIssueRecord(ctx, key, issue.ID, nil, IssueMutationScope{Payload: payload}, func(data *domain.Bootstrap, _ *domain.Issue) error { return check(data) })
			case "comment", "legacyDiscussion":
				if kind == "comment" {
					ctx = WithIssueDiscussionMutation(ctx, issue.ID, "")
				}
				err = repo.MutateWorkspace(ctx, key, "comment.created", issue.ID, nil, check)
			}
			if !errors.Is(err, abort) {
				t.Fatalf("error = %v, want callback abort", err)
			}
			committed, _ := repo.storedWorkspace(key)
			if scaleHash(t, committed) != hash || !reflect.DeepEqual(dumpWorkspaceMetadata(t, repo, key), before) || scaleHead(t, scaleFixture{repo, fixture}) != head {
				t.Fatal("failed callback changed the resident policy, SQL rows or journal head")
			}
			for _, project := range scaleIssueNative(t, repo, key, "projects").([]domain.Project) {
				if project.Name == "uncommitted" || slices.Contains(project.MemberIDs, "uncommitted") {
					t.Fatal("failed callback changed an installed project record")
				}
			}
		})
	}
}

func TestScaleReplicaWritesSurviveRestart(t *testing.T) {
	first, config := scaleOwnedStore(t)
	second, err := OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = second.Close() })
	pair := [2]*SQLiteStore{first, second}
	fixture := first.Bootstrap()
	key, issue := fixture.Workspace.URLKey, fixture.Issues[0]
	head, err := first.RecordJournalHead(t.Context(), fixture.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := first.AuthzEpoch(t.Context(), fixture.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	for index, title := range []string{"a", "b", "c", "d"} {
		before, err := pair[index%2].IssueRecord(t.Context(), key, issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		updated, err := pair[index%2].UpdateIssueRecord(context.Background(), key, issue.ID, &before.Version, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}}, func(_ *domain.Bootstrap, target *domain.Issue) error {
			target.Title = title
			return nil
		})
		if err != nil || updated.Title != title || updated.Version != before.Version+1 {
			t.Fatalf("%s update = %+v, err=%v", title, updated, err)
		}
	}
	reopened, err := OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	stored, err := reopened.IssueRecord(t.Context(), key, issue.ID)
	if err != nil || stored.Title != "d" || stored.Version != issue.Version+4 {
		t.Fatalf("reopened issue = %+v, err=%v", stored, err)
	}
	page, err := reopened.ReadCommittedChanges(t.Context(), fixture.Workspace.ID, head, 10, 256<<10)
	if err != nil || page.ResyncRequired || len(page.Transactions) != 4 || page.Next != page.Head || page.AuthzEpoch != epoch {
		t.Fatalf("reopened journal = %+v, err=%v", page, err)
	}
}

func TestScaleIssueUpdateMetadataOwnsNestedFields(t *testing.T) {
	data := domain.Bootstrap{Projects: []domain.Project{{ID: "project"}}, Trash: []domain.TrashEntry{{ID: "trash"}}}
	input := issueUpdateMetadata(data)
	assertNoSharedReferences(t, "issue input", reflect.ValueOf(data), reflect.ValueOf(input))
}

func TestScaleCommittedWritesKeepSnapshots(t *testing.T) {
	repo := mutationInputsScaleStore(t)
	fixture := repo.Bootstrap()
	key, issueID := fixture.Workspace.URLKey, fixture.Issues[0].ID
	for _, kind := range []string{"issue", "comment", "legacyDiscussion"} {
		t.Run(kind, func(t *testing.T) {
			commentID := "scale-p04-" + kind
			threadID := "scale-p04-thread-" + kind
			if kind != "issue" {
				if err := repo.MutateWorkspace(WithColdWork(t.Context(), "existing discussion subscription fixture"), key, "test.seed_thread", issueID, nil, func(data *domain.Bootstrap) error {
					data.ThreadSubscriptions = append(data.ThreadSubscriptions, domain.ThreadSubscription{ID: threadID, IssueID: issueID, CommentID: commentID, UserID: data.Viewer.ID, State: "unsubscribed"})
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			stored, _ := repo.storedWorkspace(key)
			hash := scaleHash(t, stored)
			var err error
			comment := func(data *domain.Bootstrap) error {
				data.Comments[issueID] = append(data.Comments[issueID], domain.Comment{ID: commentID, Body: kind, User: data.Viewer})
				for i := range data.ThreadSubscriptions {
					if data.ThreadSubscriptions[i].ID == threadID {
						data.ThreadSubscriptions[i].State = "subscribed"
						return nil
					}
				}
				t.Error("existing subscription missing from the discussion callback")
				return nil
			}
			ctx := scaleResourceOutputContext(t)
			switch kind {
			case "issue":
				title := "P04 committed title"
				_, err = repo.UpdateIssueRecord(ctx, key, issueID, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}}, func(_ *domain.Bootstrap, issue *domain.Issue) error { issue.Title = title; return nil })
			case "comment", "legacyDiscussion":
				if kind == "comment" {
					ctx = WithIssueDiscussionMutation(ctx, issueID, commentID)
				}
				err = repo.MutateWorkspace(ctx, key, "comment.created", issueID, nil, comment)
			}
			if err != nil {
				t.Fatal(err)
			}
			if scaleHash(t, stored) != hash {
				t.Fatal("committed write changed the prior snapshot")
			}
			if kind == "issue" {
				issue, err := repo.IssueRecord(t.Context(), key, issueID)
				if err != nil || issue.Title != "P04 committed title" {
					t.Fatal("committed title missing", err)
				}
			} else {
				var raw []byte
				var stored domain.Comment
				if err := repo.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id=?`, key, issueID, commentID).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &stored); err != nil || stored.Body != kind {
					t.Fatal("committed comment missing", err)
				}
				data, ok, err := repo.WorkspaceMetadataScoped(t.Context(), key, MetadataRecordScope{Read: []RecordKey{{"threadSubscriptions", threadID}}})
				if err != nil || !ok || len(data.ThreadSubscriptions) != 1 || data.ThreadSubscriptions[0].State != "subscribed" {
					t.Fatal("committed subscription missing", err)
				}
			}
		})
	}
}
