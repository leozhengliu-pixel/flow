package store

import (
	"errors"
	"strings"
	"testing"

	"flow/api/internal/idgen"
)

// Count only the statements after preparation. Both the ordinary stamp
// and the project boundary must be live, even when only a pending event
// or a coverage gap has changed since the preparation snapshot.
func TestProjectSplitInstallSingleProbe(t *testing.T) {
	f, writer, _, ws := completeProjectInsertFixture(t)
	ctx, id := t.Context(), f.data.Workspace.ID
	edit := func(t *testing.T, summary string) {
		t.Helper()
		if err := editSummary(summaryEditContext(ctx, f.data.Viewer), writer, ws, summary, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, mode := range []string{"pending", "coverage", "advanced", "install"} {
		t.Run(mode, func(t *testing.T) {
			peer := coldIncrementalReloadedView(t, f, ws)
			before, applied, ok := peer.residentStamp(ws)
			if !ok {
				t.Fatal("missing installed policy")
			}
			edit(t, "peer change "+mode)
			target, head, _, err := peer.readResidentPublicationStamp(ctx, ws, id)
			if err != nil || target.revision <= before.revision {
				t.Fatal("missing change", err)
			}
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			var ready bool
			var queries int
			hook := func() {
				residentReloadBeforeInstall.Store(nil)
				switch mode {
				case "pending":
					event := idgen.New("event")
					exec("INSERT INTO record_journal_event_pending(tx_id,event_id,workspace_id) VALUES(?,?,?)", idgen.New("tx"), event, id)
					t.Cleanup(func() { exec("DELETE FROM record_journal_event_pending WHERE event_id=?", event) })
				case "coverage":
					exec("INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", ws)
					t.Cleanup(func() { exec("DELETE FROM record_journal_coverage WHERE workspace_key=?", ws) })
				case "advanced":
					edit(t, "newer peer change")
				}
				ready = true
			}
			old := residentReloadBeforeInstall.Swap(&hook)
			defer residentReloadBeforeInstall.Store(old)
			observe := WithSQLStatementObserver(WithPeerInstall(ctx), func(q string) {
				if !ready {
					return
				}
				queries++
				if peer.writeMu.TryLock() {
					peer.writeMu.Unlock()
					t.Fatal("final SQL outside install lock")
				}
				if !strings.Contains(q, "workspace_cache_revisions") || !strings.Contains(q, "record_journal_event_pending") {
					t.Error("stamp and project checks used separate statements")
				}
			})
			err = peer.tryReloadKnownPublication(observe, ws, true)
			want := errResidentReloadRace
			switch mode {
			case "coverage":
				want = ErrRecordJournalCoverage
			case "install":
				want = nil
			}
			if !errors.Is(err, want) || queries != 1 {
				t.Fatalf("locked statements=%d err=%v want=%v", queries, err, want)
			}
			if mode == "install" {
				coldIncrementalAssertExact(t, f, peer, ws, mode)
				return
			}
			if stamp, pos, ok := peer.residentStamp(ws); !ok || stamp != before || pos != applied {
				t.Fatal("installed a rejected candidate")
			}
			saved, ok := knownColdPublication(coldLabelCacheKey{peer.metadataResidency, ws})
			if !ok {
				t.Fatal("lost known publication")
			}
			defer saved.source.Release()
			if mode == "advanced" {
				if !saved.buildOnly || saved.state.stamp != target || saved.state.journal == nil || saved.state.journal.head != head {
					t.Fatal("missing private peer prefix")
				}
			} else if saved.buildOnly || saved.state.stamp != before {
				t.Fatal("invalid publication advanced private prefix")
			}
		})
	}
}
