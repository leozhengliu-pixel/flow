package store

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A peer may have processed the whole prefix while this scheduler still
// sees the old installation. Each tick must use its real maintenance view.
func TestPointProjectArchivePeerCompletedPrefix(t *testing.T) {
	peer, view, workspace, snapshot, now := archiveProjectFixture(t, 101)
	if err := peer.ArchiveStaleProjects(t.Context(), workspace, snapshot, now); err != nil {
		t.Fatal(err)
	}
	last := snapshot.Projects[100].ID
	if documentPointStoredProject(t, peer, last).ArchivedAt != nil || documentPointStoredProject(t, peer, snapshot.Projects[99].ID).ArchivedAt == nil {
		t.Fatal("peer did not archive exactly the initial prefix")
	}
	events := 0
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "settings.project_archive" {
			events++
		}
	})
	var trace WorkspaceReloadTrace
	ctx := WithWorkspaceReloadTrace(t.Context(), &trace)
	before, head, ok := view.residentStamp(workspace)
	if !ok {
		t.Fatal("no resident stamp")
	}
	for tick := 1; tick <= 2; tick++ {
		read, found, err := view.BeginTeamMaintenanceRead(ctx, workspace)
		if !found || err != nil {
			t.Fatalf("tick %d found=%v err=%v", tick, found, err)
		}
		err = view.ArchiveStaleProjects(ctx, workspace, read.Data, now.Add(time.Duration(tick)*time.Minute))
		read.Close()
		if tick == 1 && err == nil {
			installed, err := view.retainMetadataLogicalSource(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			lagged := installed.behind.Load() && installed.Stamp().revision < 0
			installed.Release()
			if current, seq, ok := view.residentStamp(workspace); !ok || current != before || seq != head || !lagged || events != 0 {
				t.Fatal("empty batch certified a generation, advanced policy or published an event")
			}
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if events != 1 || documentPointStoredProject(t, peer, last).ArchivedAt == nil || trace.FullAttempts != 0 || trace.DeltaAttempts != 0 {
		t.Fatalf("after two ticks events=%d delta=%d full=%d", events, trace.DeltaAttempts, trace.FullAttempts)
	}
}

// The legacy aggregate name can first appear after we release the read
// snapshot. The imported resource belongs to a different project.
func TestPointProjectArchiveLateAggregate(t *testing.T) {
	peer, view, workspace, snapshot, now := archiveProjectFixture(t, 2)
	snapshot.Projects = snapshot.Projects[:1]
	var payload []byte
	attempts, events := 0, 0
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "settings.project_archive" {
			events++
			payload = bytes.Clone(event.Payload)
		}
	})
	ctx := WithSQLStatementObserver(t.Context(), func(query string) {
		if !strings.HasPrefix(query, "SELECT generation FROM record_journal_mode") {
			return
		}
		attempts++
		if attempts != 1 {
			return
		}
		if err := peer.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.archive_import", "", nil, func(data *domain.Bootstrap) error {
			for i := range data.Projects {
				if data.Projects[i].ID != snapshot.Projects[0].ID {
					resource := &data.Projects[i].Resources[0]
					resource.ID, resource.Title = "workspace", "import during archive"
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	if err := view.ArchiveStaleProjects(ctx, workspace, snapshot, now); err != nil {
		t.Fatal(err)
	}
	if attempts < 1 || events != 1 || !bytes.Contains(payload, []byte("import during archive")) {
		t.Fatalf("late aggregate attempts=%d events=%d entity present=%v", attempts, events, bytes.Contains(payload, []byte("import during archive")))
	}
}

func TestPointProjectArchiveDeltaIdentity(t *testing.T) {
	k := RecordKey{Kind: "apiKeys", ID: "item"}
	if !archiveDeltaIdentity([]byte(`{"name":"workspace","id":"item"}`), k) {
		t.Fatal("flat record rejected")
	}
	for _, raw := range []string{`{"id":"workspace"}`, `{"id":"workspace","id":"item"}`, `{"ID":"item"}`, `{"ID":"workspace","id":"item"}`, `{"id":"item"}{}`, `{}`, `null`, `{"id":null}`} {
		if archiveDeltaIdentity([]byte(raw), k) {
			t.Fatalf("ambiguous identity accepted: %s", raw)
		}
	}
	if archiveDeltaIdentity([]byte(`{"id":"item"}`), RecordKey{Kind: "projects", ID: "item"}) {
		t.Fatal("project can contain nested entities")
	}
}

func TestPointProjectArchiveKeepsNewerInstall(t *testing.T) {
	peer, view, workspace, snapshot, now := archiveProjectFixture(t, 1)
	if err := peer.ArchiveStaleProjects(t.Context(), workspace, snapshot, now); err != nil {
		t.Fatal(err)
	}
	current := coldIncrementalReloadedView(t, peer, workspace)
	newer, err := current.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer newer.Release()
	installed := false
	ctx := WithSQLStatementObserver(t.Context(), func(query string) {
		if installed || !strings.HasPrefix(query, "SELECT m.generation,v.version,e.epoch,") {
			return
		}
		if err := newer.Retain(); err != nil {
			t.Fatal(err)
		}
		view.installMetadataLogicalSource(workspace, newer)
		installed = true
	})
	if err := view.ArchiveStaleProjects(ctx, workspace, snapshot, now); err != nil {
		t.Fatal(err)
	}
	got, err := view.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer got.Release()
	if !installed || got != newer || got.behind.Load() {
		t.Fatal("empty archive must preserve the intervening install")
	}
}
