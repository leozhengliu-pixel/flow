package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestTeamCreateRefreshOutsideLocks(t *testing.T) {
	for _, mode := range []string{"current", "peer-project", "partial-project", "no-base", "coordinator-race", "continuous-race", "cancel", "forbidden", "callback-stale", "callback-retry"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			actor := f.data.Viewer
			const projectID = "project-before-team"
			switch mode {
			case "peer-project", "partial-project":
				creator := view
				if mode == "peer-project" {
					creator = coldIncrementalReloadedView(t, f, ws)
				} else {
					writerPeerChange(t, f, ws, 1)
				}
				if err := pointProjectCreate(ContextWithActor(t.Context(), actor), creator, ws, projectID, nil); err != nil {
					t.Fatal(err)
				}
				if mode == "partial-project" && !view.metadataResidency.logical[ws].behind.Load() {
					t.Fatal("expected partial installation after peer commit")
				}
			case "no-base", "cancel":
				writerPeerChange(t, f, ws, 1)
				forgetColdPublications(view.metadataResidency, ws)
			case "forbidden":
				actor.ID += "-not-a-member"
			}
			ctx, cancel := context.WithCancel(ContextWithActor(t.Context(), actor))
			defer cancel()
			var trace WorkspaceReloadTrace
			var locks, callbacks, scans, events int
			var coordinated bool
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, key string, apply func() error) error {
				locks++
				if key != ws {
					t.Fatal("unexpected workspace")
				}
				if mode == "continuous-race" || mode == "coordinator-race" && locks == 1 {
					writerPeerChange(t, f, ws, locks)
				}
				coordinated = true
				defer func() { coordinated = false }()
				return apply()
			}))
			ctx = WithSQLStatementObserver(WithWorkspaceReloadTrace(ctx, &trace), func(query string) {
				if !strings.Contains(query, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
					return
				}
				scans++
				if coordinated || !view.writeMu.TryLock() {
					t.Error("directory scan under lock")
				} else {
					view.writeMu.Unlock()
				}
				if mode == "cancel" {
					cancel()
				}
			})
			const teamID = "team-private-refresh"
			view.SetWebhookSink(func(workspace string, event domain.DomainEvent) {
				events++
				if coordinated || workspace != ws || event.Type != "team.created" || event.AggregateID != teamID {
					t.Error("unexpected team publication")
				}
			})
			err := view.CreateTeamRecords(ctx, ws, map[string]any{"private": true}, TeamCreateWrite{TeamID: teamID}, func(data *domain.Bootstrap) error {
				callbacks++
				if !coordinated || data.Viewer.ID != actor.ID || data.ViewerRole != "owner" || data.Workspace.ID != f.data.Workspace.ID {
					t.Fatal("incorrect callback inputs")
				}
				if err := view.checkResidentMutationCopy(ctx, ws); err != nil {
					t.Fatal("stale team callback", err)
				}
				if mode == "callback-stale" {
					return errMutationCopyStale
				}
				if mode == "callback-retry" && callbacks == 1 {
					return ErrConcurrentWrite
				}
				data.Teams = append(data.Teams, domain.Team{ID: teamID, Name: "Private probe", Key: "PRVRIG", Private: true})
				return nil
			})
			var wantErr error
			wantLocks, wantCallbacks, wantEvents := 1, 1, 1
			switch mode {
			case "cancel":
				wantErr, wantLocks, wantCallbacks, wantEvents = context.Canceled, 0, 0, 0
			case "continuous-race":
				wantErr, wantLocks, wantCallbacks, wantEvents = ErrConcurrentWrite, fullMutationAttempts, 0, 0
			case "forbidden":
				wantErr, wantCallbacks, wantEvents = ErrAuthForbidden, 0, 0
			case "callback-stale":
				wantErr, wantEvents = errMutationCopyStale, 0
			case "callback-retry":
				wantLocks, wantCallbacks = 2, 2
			case "coordinator-race":
				wantLocks = 2
			}
			if !errors.Is(err, wantErr) || locks != wantLocks || callbacks != wantCallbacks || events != wantEvents || view.metadataResidency.work.used != 0 {
				t.Fatalf("err=%v locks=%d callbacks=%d events=%d work=%d", err, locks, callbacks, events, view.metadataResidency.work.used)
			}
			if mode == "no-base" && trace.FullAttempts != 1 || mode == "current" && scans != 0 || wantEvents == 1 && (mode == "peer-project" || mode == "partial-project" || mode == "coordinator-race") && scans == 0 {
				t.Fatalf("scans=%d trace=%+v", scans, trace)
			}
			var count int
			if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='team.created' AND aggregate_id=?", f.data.Workspace.ID, teamID).Scan(&count); err != nil || count != wantEvents {
				t.Fatalf("committed team events=%d err=%v", count, err)
			}
			if wantEvents == 1 {
				stored := scaleColdTeamNative(t, view, ws)
				if !slices.ContainsFunc(stored.Teams, func(team domain.Team) bool { return team.ID == teamID && team.Private }) {
					t.Fatal("missing private team")
				}
				if (mode == "peer-project" || mode == "partial-project") && !slices.ContainsFunc(stored.Projects, func(project domain.Project) bool { return project.ID == projectID }) {
					t.Fatal("lost project on team creation")
				}
			}
		})
	}
}

// Compare the callback's complete input with the original full display pass.
// The synthetic warm image includes duplicate and empty directory keys, a
// missing user, stale members and unrelated project and issue references.
func TestTeamCreateDisplayProjection(t *testing.T) {
	for _, mode := range []string{"signed-in", "development", "development-nil", "development-empty"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f, view, ws := coldIncrementalFixture(t)
			image := legacyReferencesData(100)
			image.Workspace = f.data.Workspace
			// Leave an unrelated, unchanged collection as a traversal witness.
			image.Notifications = []domain.Notification{}
			switch mode {
			case "development-nil":
				image.Members = nil
			case "development-empty":
				image.Members = []domain.WorkspaceMember{}
			}
			stamp, _, ok := view.residentStamp(ws)
			if !ok {
				t.Fatal("fixture missing installed stamp")
			}
			source, err := captureMetadataLogicalSource(ctx, image, stamp)
			if err != nil {
				t.Fatal(err)
			}
			view.installMetadataLogicalSource(ws, source)
			request := TeamCreateWrite{TeamID: "new-private-team", SourceTeamIDs: []string{"team"}, Development: mode != "signed-in"}
			start := metadataDisplayRefreshesKept.Load()
			reference, err := view.refreshLegacyDisplayImage(ctx, source)
			if err != nil {
				t.Fatal(err)
			}
			defer reference.Release()
			want, _, err := view.loadTeamCreateInputs(ctx, reference, ws, request)
			if err != nil {
				t.Fatal(err)
			}
			defer want.close()
			expected := want.data
			domain.EnsureTeamDirectory(&expected)
			snapshotTeamMutation("team.created", request.TeamID, &expected, false)
			if mode == "development" && (len(expected.Members) == 0 || expected.Members[0].User.Name != "Last duplicate user") {
				t.Fatal("reference did not refresh stale member")
			}
			if !request.Development && (expected.Members != nil || expected.Users != nil) {
				t.Fatal("unexpected signed-in member data")
			}
			after := metadataDisplayRefreshesKept.Load()
			if after == start {
				t.Fatal("reference did not inspect an unchanged collection")
			}
			callbacks := 0
			err = view.CreateTeamRecords(ctx, ws, nil, request, func(got *domain.Bootstrap) error {
				callbacks++
				coldDecodeAssertEqual(t, mode, *got, expected)
				return ErrNoMutation
			})
			if err != nil || callbacks != 1 {
				t.Fatalf("err=%v callbacks=%d", err, callbacks)
			}
			if metadataDisplayRefreshesKept.Load() != after {
				t.Fatal("unrelated display pass ran during team creation")
			}
		})
	}
}
