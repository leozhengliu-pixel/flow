package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// The prepared image covers a peer edit. A local edit reaches SQL and
// replaces the installed source before the peer can take its install lock.
func TestProjectSplitPeerPrefix(t *testing.T) {
	for _, mode := range []string{"advance", "writer", "cancel", "generation", "coverage", "evict"} {
		t.Run(mode, func(t *testing.T) {
			f, peer, ws := summaryCompactFixture(t)
			view := coldIncrementalReloadedView(t, f, ws)
			key := coldLabelCacheKey{view.metadataResidency, ws}
			start, ok := knownColdPublication(key)
			if !ok {
				t.Fatal("missing known directory")
			}
			defer start.source.Release()
			edit := func(repo *SQLiteStore, value string) {
				t.Helper()
				if err := editSummary(summaryEditContext(t.Context(), f.data.Viewer), repo, ws, value, nil); err != nil {
					t.Fatal(err)
				}
			}
			edit(peer, "prepared")
			prepared, head, generation, err := view.readResidentPublicationStamp(t.Context(), ws, f.data.Workspace.ID)
			if err != nil || generation == "" || prepared.revision <= start.state.stamp.revision {
				t.Fatal("missing peer change", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var winner *metadataLogicalSource
			var policy copyStamp
			var applied int64
			hook := func() {
				residentReloadBeforeInstall.Store(nil)
				edit(view, "local winner")
				winner, err = view.retainMetadataLogicalSource(t.Context(), ws)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(winner.Release)
				policy, applied, ok = view.residentStamp(ws)
				if !ok || !metadataStampPrecedes(prepared, winner.committedStamp()) {
					t.Fatal("local writer did not replace the original source")
				}
				switch mode {
				case "cancel":
					cancel()
				case "generation":
					if _, err := f.db.ExecContext(t.Context(), "UPDATE record_journal_mode SET generation='rjg-prefix-moved' WHERE id=1"); err != nil {
						t.Fatal(err)
					}
				case "coverage":
					if _, err := f.db.ExecContext(t.Context(), "INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", ws); err != nil {
						t.Fatal(err)
					}
				}
			}
			if mode == "generation" {
				defer func() {
					if _, err := f.db.ExecContext(t.Context(), "UPDATE record_journal_mode SET generation=? WHERE id=1", generation); err != nil {
						t.Error(err)
					}
				}()
			}
			if mode == "coverage" {
				defer func() {
					if _, err := f.db.ExecContext(t.Context(), "DELETE FROM record_journal_coverage WHERE workspace_key=?", ws); err != nil {
						t.Error(err)
					}
				}()
			}
			residentReloadBeforeInstall.Store(&hook)
			defer residentReloadBeforeInstall.Store(nil)
			probes := 0
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				if winner == nil || !strings.HasPrefix(query, "SELECT "+metadataStampColumns) {
					return
				}
				probes++
				if !view.writeMu.TryLock() {
					t.Fatal("private prefix probe held the write lock")
				}
				view.writeMu.Unlock()
				if mode == "evict" {
					forgetColdPublications(view.metadataResidency, ws)
				}
			})
			isPeer := mode != "writer"
			if isPeer {
				ctx = WithPeerInstall(ctx)
			}
			var firstTry WorkspaceReloadTrace
			err = view.tryReloadKnownPublication(WithWorkspaceReloadTrace(ctx, &firstTry), ws, isPeer)
			if mode != "cancel" && firstTry.RaceInstall != 1 {
				t.Fatalf("expected local displacement: %+v", firstTry)
			}
			want, reads := errResidentReloadRace, 1
			switch mode {
			case "cancel":
				want, reads = context.Canceled, 0
			case "writer":
				reads = 0
			}
			if !errors.Is(err, want) || winner == nil || probes != reads {
				t.Fatalf("winner=%t probes=%d want=%d err=%v", winner != nil, probes, reads, err)
			}
			current, err := view.retainMetadataLogicalSource(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			defer current.Release()
			if now, pos, live := view.residentStamp(ws); !live || current != winner || now != policy || pos != applied {
				t.Fatal("losing build changed the visible source or policy")
			}
			saved, found := knownColdPublication(key)
			if found {
				defer saved.source.Release()
			}
			if mode == "evict" {
				if found {
					t.Fatal("private prefix resurrected evicted state")
				}
				return
			}
			if !found {
				t.Fatal("lost known directory")
			}
			if mode != "advance" {
				if saved != start {
					t.Fatal("invalid prefix displaced prior baseline")
				}
				return
			}
			if !saved.buildOnly || saved.source == winner || saved.state.stamp != prepared ||
				saved.source.Stamp() != prepared || saved.state.journal == nil || saved.state.journal.head != head {
				t.Fatal("build did not preserve the exact peer snapshot")
			}
			state, err := view.WorkspacePeerState(t.Context(), ws)
			if err != nil || state.Current {
				t.Fatal("private build appeared current", err)
			}
			var trace WorkspaceReloadTrace
			if err := view.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(t.Context()), &trace), ws); err != nil || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 {
				t.Fatalf("catch-up failed: %+v %v", trace, err)
			}
			coldIncrementalAssertExact(t, f, view, ws, "after local winner")
		})
	}
}
