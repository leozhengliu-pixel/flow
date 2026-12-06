package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestAccountSettingsAdapter(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		workspace, viewer, other := f.data.Workspace.URLKey, f.data.Viewer.ID, idgen.New("sw127-other-")
		at, disabled := time.Date(2025, 7, 8, 9, 10, 11, 0, time.UTC), false
		defaults := domain.UserSettings{
			PersonalSettingsVersion: 1, PulseSchedule: "default", CodeReviewsEnabled: true,
			MergeStrategy: "Squash and merge", CodeTheme: "Flow Light", CodeFont: "12px, Regular, Default",
			ReviewCommentsFilter: "Exclude Bots", ReviewRequests: true, GithubTeamReviewRequests: true,
			ChecksMergeQueue: true, GitAttachmentFormat: "Title", GitBranchMoveStarted: true,
			CodingToolMoveStarted: true, ChangelogUpdates: true, InviteAcceptedUpdates: true, PrivacyUpdates: true,
			UpdatedAt: at,
		}
		viewerSettings, otherSettings := defaults, defaults
		viewerSettings.UserID, viewerSettings.AgentEnabled = viewer, true
		viewerSettings.AgentInstructions = "Complete native settings"
		viewerSettings.SuggestedActionsOnComments = &disabled
		viewerSettings.CommitSigningKey = &domain.CommitSigningKey{Name: "Signing", Type: "ssh", AddedAt: at}
		otherSettings.UserID, otherSettings.Language = "different-map-value-id", "zh-CN"
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw127_seed", "", nil, func(data *domain.Bootstrap) error {
			data.UserSettings[viewer] = domain.UserSettings{
				UserID: viewer, AgentEnabled: true, AgentInstructions: viewerSettings.AgentInstructions,
				EnabledCodingTools: []string{}, SuggestedActionsOnComments: &disabled,
				UpdatedAt: at, CommitSigningKey: viewerSettings.CommitSigningKey,
			}
			data.UserSettings[other] = domain.UserSettings{UserID: otherSettings.UserID, Language: otherSettings.Language, UpdatedAt: at}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		for _, test := range []struct {
			name, workspace, user string
			settings              domain.UserSettings
			found                 bool
		}{
			{"viewer", workspace, viewer, viewerSettings, true},
			{"other-map-key", workspace, other, otherSettings, true},
			{"missing-settings", workspace, other + "-missing", domain.UserSettings{}, true},
			{"missing-workspace", workspace + "-missing", viewer, domain.UserSettings{}, false},
		} {
			for _, background := range []bool{false, true} {
				name := "request"
				if background {
					name = "background"
				}
				t.Run(test.name+"/"+name, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					var closeOutput func()
					if background {
						ctx, closeOutput = beginMetadataOutputReads(ctx)
					} else {
						request, close := beginRequestResourceReads(httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))
						ctx, closeOutput = request.Context(), close
					}
					defer closeOutput()
					warm, warmFound, err := (&server{store: repo}).requestAccountSettings(ctx, test.workspace, test.user)
					if err != nil || warmFound != test.found || !reflect.DeepEqual(warm, test.settings) {
						t.Fatalf("warm settings: found=%v, err=%v, settings=%+v", warmFound, err, warm)
					}
					got, found, err := (&server{store: view}).requestAccountSettings(ctx, test.workspace, test.user)
					if err != nil || found != test.found || !reflect.DeepEqual(got, test.settings) {
						t.Fatalf("reloaded settings: found=%v, err=%v, settings=%+v", found, err, got)
					}
					if found && view.MetadataWorkUsedForTesting() == 0 {
						t.Fatal("settings output was not transferred to its containing operation")
					}
					cancel()
					if _, err := json.Marshal(got); err != nil || found && view.MetadataWorkUsedForTesting() == 0 {
						t.Fatal("cancellation released settings before final encoding", err)
					}
					closeOutput()
					closeOutput()
					if view.MetadataWorkUsedForTesting() != 0 || repo.MetadataWorkUsedForTesting() != 0 {
						t.Fatal("settings adapter retained admission after owner close")
					}
				})
			}
		}
		bounded := &server{store: view}
		for _, closed := range []bool{false, true} {
			ctx := t.Context()
			if closed {
				var closeOutput func()
				ctx, closeOutput = beginMetadataOutputReads(ctx)
				closeOutput()
			}
			settings, found, err := bounded.requestAccountSettings(ctx, workspace, f.data.Viewer.ID)
			if !found || !errors.Is(err, store.ErrBoundedMetadataCoverage) ||
				!reflect.DeepEqual(settings, domain.UserSettings{}) || view.MetadataWorkUsedForTesting() != 0 {
				t.Fatal("unowned settings escaped or leaked", closed, found, err)
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if settings, _, err := bounded.requestAccountSettings(ctx, workspace, f.data.Viewer.ID); !errors.Is(err, context.Canceled) || !reflect.DeepEqual(settings, domain.UserSettings{}) {
			t.Fatal("canceled settings read returned data or lost the context error", err)
		}
	}
}
