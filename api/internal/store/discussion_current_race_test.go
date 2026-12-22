package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A predecessor can catch up between preflight and the writer's snapshot.
// A refusal to reuse that image says nothing about a subsequent revision.
func TestDiscussionCurrentRace(t *testing.T) {
	for _, tc := range []struct {
		name              string
		detached, advance bool
	}{
		{"source", true, true},
		{"boundary", false, true},
		{"source-current", true, false},
		{"boundary-current", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, writer, _, ws := completeProjectInsertFixture(t)
			member, _ := rotationMember(t, f, false)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			owner := ContextWithActor(ctx, f.data.Viewer)
			team := domain.Team{ID: "discussion-private", Key: "DPR", Name: "Private", Private: true}
			err := writer.CreateTeamRecords(owner, ws, map[string]any{"private": true}, TeamCreateWrite{TeamID: team.ID}, func(data *domain.Bootstrap) error {
				data.Teams = append(data.Teams, team)
				if data.TeamSettings == nil {
					data.TeamSettings = map[string]domain.TeamSettings{}
				}
				data.TeamSettings[team.ID] = domain.TeamSettings{TeamID: team.ID, Access: "private"}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			setMember := func(grant bool) {
				t.Helper()
				change, err := writer.ChangeTeamMembership(owner, TeamMembershipChangeRequest{
					WorkspaceID: f.data.Workspace.ID, TeamID: team.ID, UserID: member.ID, Member: grant, Role: "member",
				})
				if err != nil || len(change.Changes) != 1 {
					t.Fatalf("grant=%v change=%+v err=%v", grant, change, err)
				}
			}
			setMember(true)
			view := coldIncrementalReloadedView(t, f, ws)
			if err := pointProjectAdd(owner, writer, ws, "ci-project-05", "before-queue", nil); err != nil {
				t.Fatal(err)
			}

			// Hold the slot until preflight observes the old installation.
			q := &reloadQueueTest{t: t, ctx: ctx, view: view, ws: ws}
			slot, unlock, err := view.metadataResidency.reloadBuilds.acquireReload(ctx, ws, "writer")
			if err != nil {
				t.Fatal(err)
			}
			release := sync.OnceFunc(unlock)
			defer func() {
				cancel()
				release()
				q.wg.Wait()
			}()
			done := make(chan queuedReloadResult, 1)
			var phase, boundary, rechecked bool
			var advanceErr error
			q.wg.Go(func() {
				var result queuedReloadResult
				call := WithWorkspaceReloadTrace(ctx, &result.WorkspaceReloadTrace)
				call = WithSQLStatementObserver(call, func(query string) {
					// Ignore the optional queued probe before the delta snapshot.
					switch {
					case query == "SELECT phase,checkpoint FROM project_split_state WHERE workspace_id=?":
						phase = true
					case !phase || rechecked:
						return
					case strings.Contains(query, projectBoundaryColumns):
						boundary = true
					case strings.HasPrefix(query, "SELECT "+metadataStampColumns+", ("):
						// The first snapshot has closed. Commit on the peer
						// just before the independent stamp and coverage read.
						rechecked = true
						if tc.advance {
							advanceErr = pointProjectAdd(owner, writer, ws, "ci-project-08", "before-recheck", nil)
						}
					}
				})
				result.err = view.refreshCoordinatedSourceWithRetry(call, ws, true)
				done <- result
			})
			q.awaitPair(done)
			if err := view.reloadPublicationInSlot(slot, ws, true, false); err != nil {
				t.Fatal(err)
			}
			stamp, head, ok := view.residentStamp(ws)
			if !ok {
				t.Fatal("missing predecessor installation")
			}
			access, err := view.ResolveAccess(ctx, ws, member.ID, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := view.TeamRecordForAccess(ctx, access, team.ID); err != nil {
				t.Fatal(err)
			}
			if tc.detached {
				// Keep an independently verified directory at the same revision.
				other := coldIncrementalReloadedView(t, f, ws)
				known, ok := knownColdPublication(coldLabelCacheKey{other.metadataResidency, ws})
				if !ok {
					t.Fatal("missing independent directory")
				}
				defer known.source.Release()
				old := replaceKnownPublication(coldLabelCacheKey{view.metadataResidency, ws}, known.source, known.state)
				if old == nil {
					t.Fatal("missing original directory")
				}
				old.Release()
				if known.source == old || known.state.stamp != stamp {
					t.Fatal("expected distinct sources at the same revision")
				}
			}
			// Revocation advances the epoch and head at the same revision.
			// Reuse of the original directory must reject the old epoch.
			setMember(false)
			state, err := view.WorkspacePeerState(ctx, ws)
			if err != nil || state.Pending || state.MetadataRevision != stamp.revision || state.Head <= head || state.AuthzEpoch == access.AuthzEpoch {
				t.Fatalf("expected a policy-only change: %+v err=%v", state, err)
			}
			release()
			got := <-done
			if !rechecked || boundary == tc.detached || advanceErr != nil {
				t.Fatalf("phase=%v boundary=%v recheck=%v peer commit=%v result=%+v", phase, boundary, rechecked, advanceErr, got)
			}
			live, err := readMetadataStamp(ctx, view.db, ws)
			if err != nil || tc.advance && !metadataStampPrecedes(stamp, live) || !tc.advance && live != stamp {
				t.Fatalf("unexpected peer revision %v -> %v err=%v", stamp, live, err)
			}
			var want error
			if tc.advance {
				want = errResidentReloadRace
			}
			if !errors.Is(got.err, want) || got.DeltaAttempts != 1 || got.FullAttempts != 0 || got.LockedReload != 0 || q.members() != 0 {
				t.Fatalf("unexpected discussion refresh: %+v", got)
			}
			if current, applied, ok := view.residentStamp(ws); !ok || current != stamp || applied != head {
				t.Fatal("refused reuse changed the installation")
			}
			if _, err := view.TeamRecordForAccess(ctx, access, team.ID); !errors.Is(err, ErrAuthForbidden) {
				t.Fatalf("old grant survived revocation: %v", err)
			}
			fresh, err := view.ResolveAccess(ctx, ws, member.ID, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := view.TeamRecordForAccess(ctx, fresh, team.ID); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("private team visible after revocation: %v", err)
			}
		})
	}
}
