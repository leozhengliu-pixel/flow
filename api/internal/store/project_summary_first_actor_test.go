package store

import (
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// A membership can be active before its directory entry arrives. The first
// summary edit must fill that entry without selecting a different viewer.
// The next edit by the same member must leave the authorization epoch alone.
func TestProjectScopedSummaryFirstActor(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	actor, token := rotationMember(t, f, false)
	view := coldIncrementalReloadedView(t, f, ws)
	before := readSummaryRotation(t, f, actor, false, false)
	view.mu.RLock()
	selected := view.lastWorkspaceKey
	view.mu.RUnlock()
	if before.viewer.ID == actor.ID || selected != ws {
		t.Fatal("need another member in the already selected workspace")
	}
	var events []domain.RealtimeEvent
	view.SetRealtimeSink(func(workspace string, event domain.RealtimeEvent) {
		if workspace != ws {
			t.Error("published to another workspace")
		}
		events = append(events, event)
	})
	for i, summary := range []string{"first member edit", "repeat member edit"} {
		write := WithProjectResourceSession(summaryEditContext(t.Context(), actor), token, allowProjectFixtureMethod)
		var shared, exclusive, callbacks int
		write = WithSQLStatementObserver(write, func(q string) {
			root := strings.Contains(q, "field='@core'") && strings.Contains(q, "record_key='root'")
			if root && strings.Contains(q, "FOR SHARE") {
				shared++
			}
			if (root || strings.Contains(q, "FROM workspace_states")) && strings.Contains(q, "FOR UPDATE") ||
				strings.HasPrefix(q, "UPDATE workspace_states SET") {
				exclusive++
			}
		})
		if err := editSummary(write, view, ws, summary, func(data *domain.Bootstrap) error {
			callbacks++
			if !resourceWireEqual(data.Viewer, actor) || data.ViewerRole != "member" ||
				len(data.ViewerTeamIDs) != 1 || data.ViewerTeamIDs[0] != f.data.Teams[0].ID {
				t.Error("summary callback lost the session actor or grants")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		if exclusive != 0 || view.dialect != "sqlite" && shared == 0 {
			t.Errorf("edit %d root locks shared=%d exclusive=%d", i+1, shared, exclusive)
		}
		after := readSummaryRotation(t, f, actor, true, false)
		if after.root != before.root || !resourceWireEqual(after.viewer, before.viewer) || !resourceWireEqual(after.account, before.account) {
			t.Errorf("edit %d changed default viewer, account or root (version delta %d)", i+1, after.root-before.root)
		}
		if after.member != 1 || after.owner != before.owner || after.usersField != before.usersField+1 || after.epoch != before.epoch+1 {
			t.Errorf("edit %d member version=%d owner delta=%d users delta=%d epoch delta=%d", i+1, after.member,
				after.owner-before.owner, after.usersField-before.usersField, after.epoch-before.epoch)
		}
		if after.project != before.project+int64(i+1) || documentPointStoredProject(t, f, summaryProjectID).Summary != summary {
			t.Fatalf("edit %d lost or duplicated the project change", i+1)
		}
		policy, ok := view.storedWorkspace(ws)
		if !ok || !resourceWireEqual(policy.Viewer, before.viewer) {
			t.Errorf("edit %d changed the installed policy viewer", i+1)
		}
		source, err := view.retainMetadataLogicalSource(t.Context(), ws)
		if err != nil {
			t.Fatal(err)
		}
		image, err := source.Select(t.Context(), MetadataRecordScope{Read: []RecordKey{{"users", actor.ID}}}, 1<<20)
		correct := err == nil && resourceWireEqual(image.Viewer, before.viewer) && len(image.Users) == 1 && resourceWireEqual(image.Users[0], actor)
		source.Release()
		if !correct {
			t.Errorf("edit %d installed the wrong viewer or directory entry: %v", i+1, err)
		}
		if callbacks != 1 || len(events) != i+1 {
			t.Fatalf("edit %d callbacks=%d cumulative publications=%d", i+1, callbacks, len(events))
		}
		e := events[i]
		if e.ID == "" || e.ActorID != actor.ID || e.Type != "project.updated" || e.AggregateID != summaryProjectID || i > 0 && e.ID == events[i-1].ID {
			t.Fatal("wrong actor, project or event identity")
		}
		var total, matching int
		err = f.db.QueryRowContext(t.Context(), `SELECT COUNT(*),COUNT(CASE WHEN id=? AND actor_id=? THEN 1 END)
			FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=?`,
			e.ID, actor.ID, f.data.Workspace.ID, summaryProjectID).Scan(&total, &matching)
		if err != nil || total != i+1 || matching != 1 {
			t.Fatalf("edit %d events=%d matching=%d err=%v", i+1, total, matching, err)
		}
	}
}
