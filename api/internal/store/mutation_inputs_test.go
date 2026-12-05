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
	// These callbacks compare against the installed legacy snapshot.
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	repo := mutationInputsScaleStore(t)
	fixture := repo.Bootstrap()
	key, issue := fixture.Workspace.URLKey, fixture.Issues[0]
	abort := errors.New("callback abort")
	for _, kind := range []string{"issue", "issueFallback", "comment", "scoped"} {
		t.Run(kind, func(t *testing.T) {
			stored, _ := repo.storedWorkspace(key)
			hash := scaleHash(t, stored)
			check := func(data *domain.Bootstrap) error {
				source, input := reflect.ValueOf(stored), reflect.ValueOf(*data)
				for _, field := range persistedMetadataFields() {
					if field.name != "projects" && !input.Field(field.index).IsZero() {
						assertNoSharedReferences(t, field.name, source.Field(field.index), input.Field(field.index))
					}
				}
				for _, project := range data.Projects {
					index := slices.IndexFunc(stored.Projects, func(original domain.Project) bool { return original.ID == project.ID })
					if index < 0 {
						t.Fatal("unknown callback project")
					}
					assertNoSharedReferences(t, "project", reflect.ValueOf(stored.Projects[index]), reflect.ValueOf(project))
				}
				// A concurrent reader retains the committed copy while the callback
				// mutates its own nested containers. The race run checks both sides.
				read := make(chan [32]byte, 1)
				go func() { read <- scaleHash(t, stored) }()
				data.Teams[0].Name = "uncommitted"
				data.TeamSettings[data.Teams[0].ID] = domain.TeamSettings{TeamID: "uncommitted"}
				data.Users[0].Name = "uncommitted"
				if len(data.Projects) > 0 {
					data.Projects[0].Name = "uncommitted"
				}
				if got := <-read; got != hash || scaleHash(t, stored) != hash {
					t.Fatal("callback changed the committed snapshot")
				}
				return abort
			}
			var err error
			switch kind {
			case "issue", "issueFallback":
				var payload any = domain.IssueUpdateInput{}
				if kind == "issueFallback" {
					payload = map[string]string{"automation": "test"}
				}
				_, err = repo.UpdateIssueRecord(t.Context(), key, issue.ID, nil, IssueMutationScope{Payload: payload}, func(data *domain.Bootstrap, _ *domain.Issue) error { return check(data) })
			case "comment":
				err = repo.mutateIssueScope(WithIssueDiscussionMutation(t.Context(), issue.ID, ""), key, "comment.created", nil, func(data *domain.Bootstrap) (string, error) { return issue.ID, check(data) })
			case "scoped":
				err = repo.mutateScoped(WithIssueDiscussionMutation(t.Context(), issue.ID, ""), key, "comment.created", nil, MutationScope{IssueIDs: []string{issue.ID}}, func(data *domain.Bootstrap) (string, error) { return issue.ID, check(data) })
			}
			if !errors.Is(err, abort) {
				t.Fatalf("error = %v, want callback abort", err)
			}
			committed, _ := repo.storedWorkspace(key)
			if scaleHash(t, committed) != hash {
				t.Fatal("failed callback changed metadata")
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
	for _, kind := range []string{"issue", "comment", "scoped"} {
		t.Run(kind, func(t *testing.T) {
			stored, _ := repo.storedWorkspace(key)
			hash := scaleHash(t, stored)
			var err error
			comment := func(data *domain.Bootstrap) (string, error) {
				data.Comments[issueID] = append(data.Comments[issueID], domain.Comment{ID: "scale-p04-" + kind, Body: kind, User: data.Viewer})
				data.ThreadSubscriptions = append(data.ThreadSubscriptions, domain.ThreadSubscription{ID: "scale-p04-thread-" + kind, IssueID: issueID, CommentID: "scale-p04-" + kind, UserID: data.Viewer.ID, State: "subscribed"})
				return issueID, nil
			}
			switch kind {
			case "issue":
				title := "P04 committed title"
				_, err = repo.UpdateIssueRecord(t.Context(), key, issueID, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}}, func(_ *domain.Bootstrap, issue *domain.Issue) error { issue.Title = title; return nil })
			case "comment":
				err = repo.mutateIssueScope(WithIssueDiscussionMutation(t.Context(), issueID, ""), key, "comment.created", nil, comment)
			case "scoped":
				err = repo.mutateScoped(WithIssueDiscussionMutation(t.Context(), issueID, ""), key, "comment.created", nil, MutationScope{IssueIDs: []string{issueID}}, comment)
			}
			if err != nil {
				t.Fatal(err)
			}
			if scaleHash(t, stored) != hash {
				t.Fatal("committed write changed the prior snapshot")
			}
		})
	}
}
