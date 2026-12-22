package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectScopedSummaryActorOnly(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	actor, token := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	before := readSummaryRotation(t, f, actor, true, false)
	if before.viewer.ID == actor.ID {
		t.Fatal("need a different stored viewer")
	}
	var events []domain.RealtimeEvent
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events = append(events, e) })
	ctx := WithProjectResourceSession(summaryEditContext(t.Context(), actor), token, allowProjectFixtureMethod)
	calls := 0
	if err := editSummary(ctx, view, ws, "actor only", func(b *domain.Bootstrap) error {
		calls++
		if !resourceWireEqual(b.Viewer, actor) || b.ViewerRole != "member" || len(b.Users) != 1 || !resourceWireEqual(b.Users[0], actor) ||
			len(b.ViewerTeamIDs) != 1 || b.ViewerTeamIDs[0] != f.data.Teams[0].ID {
			t.Fatal("callback lost the session editor or team grants")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	after := readSummaryRotation(t, f, actor, true, false)
	if after.root != before.root || after.epoch != before.epoch || after.usersField != before.usersField || after.member != before.member ||
		after.project != before.project+1 || !resourceWireEqual(after.viewer, before.viewer) || !resourceWireEqual(after.account, before.account) {
		t.Fatal("summary must change only its project, leaving viewer, directory and account intact")
	}
	if calls != 1 || len(events) != 1 || events[0].ActorID != actor.ID || events[0].AggregateID != summaryProjectID || events[0].Type != "project.updated" {
		t.Fatalf("callbacks=%d events=%d or wrong actor", calls, len(events))
	}
	for _, replica := range []*SQLiteStore{view, coldIncrementalReloadedView(t, f, ws)} {
		policy, ok := replica.storedWorkspace(ws)
		if !ok || !resourceWireEqual(policy.Viewer, before.viewer) {
			t.Fatal("installed or reloaded viewer changed")
		}
	}
}

// The existing parallel fixture uses the stored viewer for both writes.
// Here two different members must acquire their project rows concurrently
// even when neither of them is the workspace's default viewer.
func TestProjectScopedSummaryParallelActors(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires concurrent SQL writers")
	}
	f, _, ws := coldIncrementalFixture(t)
	var users [2]domain.User
	var tokens [2]string
	for i := range users {
		users[i], tokens[i] = rotationMember(t, f, true)
	}
	before := readSummaryRotation(t, f, users[0], true, false)
	if users[0].ID == users[1].ID || before.viewer.ID == users[0].ID || before.viewer.ID == users[1].ID {
		t.Fatal("expected distinct members and a third default viewer")
	}
	view := coldIncrementalReloadedView(t, f, ws)
	ids := [2]string{summaryProjectID, "ci-project-08"}
	values := [2]string{"left by A", "right by B"}
	var published [2]atomic.Int32
	view.SetRealtimeSink(func(workspace string, event domain.RealtimeEvent) {
		for i, id := range ids {
			if workspace == ws && event.Type == "project.updated" && event.AggregateID == id && event.ActorID == users[i].ID {
				published[i].Add(1)
				return
			}
		}
		t.Error("publication attributed to the wrong editor or project")
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var arrived atomic.Int32
	ready := make(chan struct{})
	var group sync.WaitGroup
	for i := range ids {
		group.Go(func() {
			write := WithProjectResourceSession(summaryEditContext(ctx, users[i]), tokens[i], allowProjectFixtureMethod)
			var calls, updates, shared, profile, physical int
			write = WithSQLStatementObserver(write, func(q string) {
				if strings.Contains(q, "field='@core'") && strings.Contains(q, "record_key='root'") {
					if strings.Contains(q, "FOR UPDATE") {
						t.Error("exclusive root version lock")
						cancel()
					}
					if strings.HasSuffix(q, " FOR SHARE") {
						shared++
					}
				}
				if strings.Contains(q, "FROM workspace_states") && strings.Contains(q, "FOR UPDATE") ||
					strings.HasPrefix(q, "UPDATE workspace_states SET") {
					t.Error("exclusive workspace row")
					cancel()
				}
				if strings.Contains(q, "FROM auth_users WHERE id=? FOR SHARE") {
					profile++
				}
				if strings.Contains(q, "FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=? FOR UPDATE NOWAIT") {
					physical++
				}
				if !strings.HasPrefix(q, "UPDATE workspace_metadata_records SET data=") {
					return
				}
				updates++
				if updates == 1 {
					if shared != 1 || profile != 1 || physical != 1 {
						t.Errorf("before UPDATE root=%d profile=%d project=%d", shared, profile, physical)
						cancel()
					}
					if arrived.Add(1) == 2 {
						close(ready)
					}
					select {
					case <-ready:
					case <-ctx.Done():
						t.Error("separate projects serialized before UPDATE")
					}
				}
			})
			scope := MetadataRecordScope{Write: []RecordKey{{"projects", ids[i]}}}
			ok, err := view.TryProjectSummary(write, ws, f.data.Workspace.ID, ids[i], domain.ProjectMutationInput{Summary: &values[i]}, scope, func(b *domain.Bootstrap) error {
				calls++
				if len(b.Projects) != 1 || b.Projects[0].ID != ids[i] || !resourceWireEqual(b.Viewer, users[i]) || b.ViewerRole != "member" {
					return errors.New("wrong project or editor")
				}
				b.Projects[0].Summary = values[i]
				b.Projects[0].UpdatedAt = time.Now().UTC()
				return nil
			})
			if err != nil || !ok || calls != 1 || updates != 1 || shared != 1 || profile == 0 {
				cancel()
				t.Errorf("writer %d handled=%t err=%v callbacks=%d updates=%d root reads=%d account locks=%d", i, ok, err, calls, updates, shared, profile)
			}
		})
	}
	group.Wait()
	if arrived.Load() != 2 {
		t.Fatal("both writers must reach UPDATE")
	}
	for i, id := range ids {
		var total, matching int
		if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*),COUNT(CASE WHEN actor_id=? THEN 1 END) FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=?", users[i].ID, f.data.Workspace.ID, id).Scan(&total, &matching); err != nil || total != 1 || matching != 1 || published[i].Load() != 1 {
			t.Fatalf("writer %d events=%d matching=%d published=%d err=%v", i, total, matching, published[i].Load(), err)
		}
		if documentPointStoredProject(t, f, id).Summary != values[i] {
			t.Fatal("lost a committed project")
		}
	}
	after := readSummaryRotation(t, f, users[0], true, false)
	if after.root != before.root || after.usersField != before.usersField || after.epoch != before.epoch || !resourceWireEqual(after.viewer, before.viewer) || !resourceWireEqual(after.account, before.account) {
		t.Fatal("an editor changed the workspace root, directory or account")
	}
	if err := view.RefreshInstalledMetadataSource(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	policy, ok := view.storedWorkspace(ws)
	if !ok || !resourceWireEqual(policy.Viewer, before.viewer) {
		t.Fatal("catch-up installed a session editor as the default viewer")
	}
}
