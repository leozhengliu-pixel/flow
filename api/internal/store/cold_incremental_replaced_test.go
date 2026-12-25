package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// A committed project edit is visible to the reload snapshot before its local
// installation. Publish a separately prepared, certified image of that edit
// after the reload has decided to rebuild. Count work on the losing attempt.
func TestColdIncrementalPublicationReplacedBase(t *testing.T) {
	for _, phase := range []string{"before-scan", "at-scan", "cancel"} {
		t.Run(phase, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			peer := coldIncrementalReloadedView(t, f, ws)
			if err := editSummary(summaryEditContext(t.Context(), f.data.Viewer), peer, ws, "installed by another publisher", nil); err != nil {
				t.Fatal(err)
			}
			known, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws})
			if !ok {
				t.Fatal("missing publication base")
			}
			defer known.source.Release()
			winner, err := view.prepareColdPublication(t.Context(), &coldPublishBase{workspace: ws, source: known.source, state: known.state})
			if err != nil || winner == nil {
				t.Fatalf("no project change to install: %v", err)
			}
			defer winner.close()
			source := winner.source
			stamp, head, generation, err := view.readResidentPublicationStamp(t.Context(), ws, f.data.Workspace.ID)
			if err != nil || stamp != winner.state.stamp || stamp == known.state.stamp || generation == "" || generation != winner.state.generation || head < winner.head {
				t.Fatalf("uncertified project publication: %v", err)
			}
			winner.journalAdvanced = head > winner.head
			// No more writes in this fixture. Transfer the prepared source
			// without waiting on a second connection or a second build slot.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var trace WorkspaceReloadTrace
			var installed bool
			var scans, bodies int
			ctx = WithSQLStatementArgsObserverForTesting(WithWorkspaceReloadTrace(ctx, &trace), func(query string, args []any) {
				scan := strings.Contains(query, "FROM workspace_metadata_records r LEFT JOIN record_versions v") && strings.HasSuffix(query, "WHERE r.workspace_key=?")
				if scan {
					scans++
				}
				if len(args) == 4 && args[1] == ws && args[2] == "projects" && strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?") {
					bodies++
				}
				trigger := query == "SELECT enabled,capturing,generation FROM record_journal_mode WHERE id=1"
				if phase == "at-scan" {
					trigger = scan
				}
				if installed || !trigger {
					return
				}
				if !view.writeMu.TryLock() {
					t.Fatal("reload holds writeMu while preparing")
				}
				defer view.writeMu.Unlock()
				if err := winner.install(view, ws, nil); err != nil {
					t.Fatal(err)
				}
				installed = true
				if phase == "cancel" {
					cancel()
				}
			})
			err = view.RefreshInstalledMetadataSource(ctx, ws)
			t.Logf("installed=%t scans=%d bodies=%d attempts=%d races=%d", installed, scans, bodies, trace.DeltaAttempts, trace.DeltaRaces)
			if !installed || trace.FullAttempts != 0 || trace.LockedReload != 0 {
				t.Fatal("missed the intended incremental interleaving")
			}
			if phase == "cancel" {
				if !errors.Is(err, context.Canceled) || trace.DeltaAttempts != 1 {
					t.Fatalf("unexpected cancellation: %v", err)
				}
			} else if err != nil || trace.DeltaAttempts != 2 || trace.DeltaRaces != 1 {
				t.Fatalf("expected one conflict and a fresh recheck: %v", err)
			}
			current, err := view.retainMetadataLogicalSource(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			defer current.Release()
			policy, applied, ok := view.residentStamp(ws)
			if !ok || current != source || current.behind.Load() || policy != stamp || applied != winner.head {
				t.Fatal("replaced the winning publication or advanced its head")
			}
			coldIncrementalAssertExact(t, f, view, ws, "after local replacement")
			wantScans := 0
			if phase == "at-scan" {
				wantScans = 1
			}
			if scans != wantScans || bodies != 0 {
				t.Errorf("obsolete preparation: version scans=%d want=%d, project body reads=%d want=0", scans, wantScans, bodies)
			}
		})
	}
}
