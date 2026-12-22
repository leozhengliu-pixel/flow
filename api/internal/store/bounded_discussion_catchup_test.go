package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestIssueCommentCreationBehindPeer(t *testing.T) {
	for _, mode := range []string{"incremental", "no-base", "race", "cancel", "suspend", "role-change"} {
		t.Run(mode, func(t *testing.T) {
			f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Before"}}, nil)
			workspace, actor := f.data.Workspace.URLKey, f.data.Viewer
			if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
				t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
			}
			view := coldIncrementalReloadedView(t, f, workspace)
			if mode == "no-base" {
				forgetColdPublications(view.metadataResidency, workspace)
			}
			renameStoredProject(t, f.SQLiteStore, workspace, issue.Project.ID, "Peer")
			base, err := readMetadataStamp(t.Context(), f.db, workspace)
			if err != nil || view.residentPeerSourceCurrent(workspace, base) {
				t.Fatalf("expected a peer commit missing from the installed source: %v", err)
			}
			prior := eventIDs(t, view, workspace)
			var scans, locked, callbacks, publications, builds int
			var name string
			observe := func(query string) {
				if !strings.Contains(query, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
					return
				}
				scans++
				if view.writeMu.TryLock() {
					view.writeMu.Unlock()
				} else {
					locked++
				}
			}
			// The old post-commit reload uses the store lifetime. A pre-write
			// refresh uses the request context. Observe both on this test view.
			view.lifecycle = WithSQLStatementObserver(t.Context(), observe)
			ctx, cancel := context.WithCancel(WithSQLStatementObserver(ContextWithActor(scaleResourceOutputContext(t), actor), observe))
			defer cancel()
			hook := func() {
				builds++
				if mode == "race" && builds <= 2 {
					renameStoredProject(t, f.SQLiteStore, workspace, issue.Project.ID, []string{"Intervening", "Latest"}[builds-1])
				}
				if builds != 1 {
					return
				}
				switch mode {
				case "cancel":
					cancel()
				case "suspend":
					if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, actor.ID); err != nil {
						t.Fatal(err)
					}
				case "role-change":
					// The actor remains active. Re-reading status alone cannot
					// protect the authorization decision across the refresh.
					if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_memberships SET role='guest' WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, actor.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
			previous := residentReloadBeforeInstall.Swap(&hook)
			defer residentReloadBeforeInstall.Store(previous)
			view.SetRealtimeSink(func(string, domain.RealtimeEvent) { publications++ })
			input := domain.CommentCreateInput{Body: "Read current project"}
			err = view.MutateIssueCommentCreation(ctx, workspace, issue.ID, input, input, func(data *domain.Bootstrap) error {
				callbacks++
				if i := slices.IndexFunc(data.Projects, func(p domain.Project) bool { return p.ID == issue.Project.ID }); i >= 0 {
					name = data.Projects[i].Name
				}
				data.Comments[issue.ID] = append(data.Comments[issue.ID], domain.Comment{
					ID: "comment_peer", Version: 1, Body: input.Body, User: data.Viewer, CreatedAt: time.Now().UTC(),
				})
				return nil
			})
			residentReloadBeforeInstall.Store(previous)
			events := len(newEvents(t, view, workspace, prior))
			t.Logf("scans=%d locked=%d builds=%d callbacks=%d project=%q events=%d signals=%d", scans, locked, builds, callbacks, name, events, publications)
			wantBuilds, wantName := 1, "Peer"
			if mode == "race" {
				wantBuilds, wantName = 3, "Latest"
				latest, readErr := readMetadataStamp(t.Context(), f.db, workspace)
				if readErr != nil {
					t.Fatal(readErr)
				}
				base = latest
			}
			if scans != wantBuilds || locked != 0 || builds != wantBuilds {
				t.Errorf("expected %d off-lock builds, got %d builds, %d scans, %d under writeMu", wantBuilds, builds, scans, locked)
			}
			if mode == "cancel" || mode == "suspend" || mode == "role-change" {
				want := context.Canceled
				if mode == "suspend" {
					want = ErrAuthForbidden
				} else if mode == "role-change" {
					want = ErrResourceAccessChanged
				}
				if !errors.Is(err, want) || callbacks != 0 || events != 0 || publications != 0 {
					t.Fatalf("comment not rejected before callback: %v, want %v", err, want)
				}
				return
			}
			if err != nil || callbacks != 1 || name != wantName || events != 1 || publications != 1 || !view.residentPeerSourceCurrent(workspace, base) {
				t.Fatalf("expected one comment on the refreshed project: %v", err)
			}
		})
	}
}
