package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestScopedIssuePointRefreshOutsideLocks(t *testing.T) {
	for _, profile := range []string{"release", "timing"} {
		for _, mode := range []string{"delta", "no-base", "cancel", "callback", "coordinator-race", "forbidden"} {
			timing := profile == "timing"
			if timing && mode == "forbidden" || !timing && mode == "coordinator-race" {
				continue
			}
			t.Run(profile+"/"+mode, func(t *testing.T) {
				f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Scoped issue"}}, nil)
				ws := f.data.Workspace.URLKey
				view := coldIncrementalReloadedView(t, f, ws)
				const releaseID = "issue-refresh-release"
				const timezone = "Asia/Kathmandu"
				var committed copyStamp
				advance := func() {
					t.Helper()
					if timing {
						// Use the same canonical team-settings seed as the
						// recurrence writer differential. Check the peer row
						// independently of both the view and its projection.
						data, found := f.WorkspaceMetadata(ws)
						if !found {
							t.Fatal("missing peer metadata")
						}
						data = withStoredProjectProgress(t, f.SQLiteStore, ws, data)
						if data.TeamSettings == nil {
							data.TeamSettings = map[string]domain.TeamSettings{}
						}
						settings := data.TeamSettings[issue.Team.ID]
						settings.TeamID, settings.Timezone = issue.Team.ID, timezone
						data.TeamSettings[issue.Team.ID] = settings
						writeFullMetadata(t, f.SQLiteStore, ws, data)
						var raw []byte
						if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='teamSettings' AND record_key=?", ws, issue.Team.ID).Scan(&raw); err != nil {
							t.Fatal("peer team settings", err)
						}
						var row domain.TeamSettings
						if err := json.Unmarshal(raw, &row); err != nil || row.Timezone != timezone || row.TeamID != issue.Team.ID {
							t.Fatalf("peer team=%q timezone=%q err=%v", row.TeamID, row.Timezone, err)
						}
					} else if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "scale_p21.issue_refresh", "", nil, func(data *domain.Bootstrap) error {
						data.Releases = []domain.Release{{ID: releaseID, Name: "Peer release"}}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					var err error
					committed, err = readMetadataStamp(t.Context(), f.db, ws)
					if err != nil {
						t.Fatal(err)
					}
				}
				if mode != "coordinator-race" {
					advance()
				}
				if mode == "no-base" || mode == "cancel" {
					forgetColdPublications(view.metadataResidency, ws)
				}
				var calls, locks, scans, lockedScans int
				coordinated := false
				if timing {
					view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, key string, apply func() error) error {
						locks++
						if key != ws {
							t.Fatal("wrong workspace")
						}
						if mode == "coordinator-race" && locks == 1 {
							advance()
						}
						coordinated = true
						defer func() { coordinated = false }()
						return apply()
					}))
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				actor := f.data.Viewer
				if mode == "forbidden" {
					actor.ID = "missing-member"
				}
				ctx = ContextWithActor(ctx, actor)
				event := "issue.releases_updated"
				if timing {
					event = "issue.updated"
					ctx = ContextWithIssueRecurrenceTimingMutation(WithMutationScope(ctx, MutationScope{IssueIDs: []string{issue.ID}}))
				} else {
					ctx = ContextWithIssueReleasesMutation(WithIssueRecordMutations(ctx, issue.ID), issue.ID, []string{releaseID})
				}
				owner, err := view.BeginMetadataJSONRead(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer owner.Close()
				ctx = WithSQLStatementObserver(owner.Context(ctx), func(q string) {
					if !strings.Contains(q, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
						return
					}
					scans++
					if coordinated || !view.writeMu.TryLock() {
						lockedScans++
					} else {
						view.writeMu.Unlock()
					}
					if mode == "cancel" {
						cancel()
					}
				})
				err = view.MutateWorkspace(ctx, ws, event, issue.ID, nil, func(data *domain.Bootstrap) error {
					calls++
					if coordinated != timing || len(data.Issues) != 1 || data.Issues[0].ID != issue.ID || data.Viewer.ID != actor.ID {
						t.Fatal("wrong scope or coordination")
					}
					source, err := view.retainMetadataLogicalSource(t.Context(), ws)
					if err != nil {
						t.Fatal(err)
					}
					defer source.Release()
					if source.Stamp() != committed || source.behind.Load() {
						t.Fatalf("installed=%v peer=%v behind=%t", source.Stamp(), committed, source.behind.Load())
					}
					if timing {
						team := data.Issues[0].Team.ID
						if settings, ok := data.TeamSettings[team]; team != issue.Team.ID || !ok || settings.Timezone != timezone {
							installed := scaleIssueNative(t, view, ws, "teamSettings").(map[string]domain.TeamSettings)
							t.Fatalf("team=%q present=%t projected=%q installed=%q peer=%q", team, ok, settings.Timezone, installed[issue.Team.ID].Timezone, timezone)
						}
					} else if len(data.Releases) != 1 || data.Releases[0].Name != "Peer release" {
						t.Fatal("stale release inputs")
					}
					if mode == "callback" {
						return errMutationCopyStale
					}
					return ErrNoMutation
				})
				if scans == 0 || lockedScans != 0 {
					t.Fatalf("scans=%d locked=%d err=%v", scans, lockedScans, err)
				}
				wantCalls, wantLocks := 1, 0
				if timing {
					wantLocks = 1
				}
				var wantErr error
				switch mode {
				case "coordinator-race":
					wantLocks = 2
				case "callback":
					wantErr = errMutationCopyStale
				case "forbidden":
					wantCalls, wantErr = 0, ErrAuthForbidden
				case "cancel":
					wantCalls, wantLocks, wantErr = 0, 0, context.Canceled
				}
				if !errors.Is(err, wantErr) || calls != wantCalls || locks != wantLocks {
					t.Fatalf("err=%v callbacks=%d coordination attempts=%d", err, calls, locks)
				}
			})
		}
	}
}
