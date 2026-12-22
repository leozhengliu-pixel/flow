package store

import (
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// One writer, no contenders. The installed generation must be visible
// before the independent numbering transaction, with the local lock free.
func TestProjectScopedSummaryUnlockAfterInstall(t *testing.T) {
	for _, mode := range []string{"existing", "joining"} {
		t.Run(mode, func(t *testing.T) {
			existing := mode == "existing"
			f, _, ws := coldIncrementalFixture(t)
			actor, token := rotationMember(t, f, existing)
			view := coldIncrementalReloadedView(t, f, ws)
			ctx := WithProjectResourceSession(summaryEditContext(t.Context(), actor), token, allowProjectFixtureMethod)
			var committed, numbering, sequenced, published int
			free := func() bool {
				if !view.writeMu.TryLock() {
					return false
				}
				view.writeMu.Unlock()
				return true
			}
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				if committed == 0 || sequenced != 0 {
					return
				}
				if strings.Contains(query, "SELECT COUNT(*) FROM domain_events WHERE seq IS NULL AND") || strings.Contains(query, "SELECT pg_advisory_xact_lock(") {
					numbering++
					if !free() {
						t.Error("event numbering holds writeMu")
					}
				}
			})
			f.db.commitHooks.Store(&commitHooks{
				afterCommit: func(tx *sqlTx) {
					if tx.metadataCommitStamps[ws] == nil {
						return
					}
					committed++
					if !free() || published != 0 {
						t.Error("SQL commit held writeMu or delivered before installation")
					}
				},
				afterSequence: func(tx *sqlTx) {
					capture := tx.metadataCommitStamps[ws]
					if capture == nil {
						return
					}
					sequenced++
					if !free() {
						t.Error("writeMu still held after event numbering")
					}
					stamp, ready := capture.result()
					source, err := view.retainMetadataLogicalSource(t.Context(), ws)
					if err != nil {
						t.Fatal(err)
					}
					defer source.Release()
					if !ready || source.committedStamp() != stamp || published != 0 {
						t.Error("committed image not installed before delivery")
					}
					if existing {
						if source.behind.Load() || !view.residentPeerSourceCurrent(ws, stamp) || source.Stamp() != stamp {
							t.Error("current generation missing before delivery")
						}
					} else if !source.behind.Load() || view.residentPeerSourceCurrent(ws, stamp) || source.Stamp().revision >= 0 {
						t.Error("joining member certified before loading dependent fields")
					}
				},
			})
			defer f.db.commitHooks.Store(nil)
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				published++
				if view.InstalledProjectEvent(ws, e.ID) != existing || view.InstalledProjectEvent(ws, "") || view.InstalledProjectEvent(ws, e.ID+"-different") || view.InstalledProjectEvent(ws+"-different", e.ID) {
					t.Error("receipt does not match the exact installed event")
				}
				if sequenced != 1 || !free() || e.AggregateID != summaryProjectID || e.ActorID != actor.ID || f.DomainEventSeq(t.Context(), e.ID) <= 0 {
					t.Error("incorrect event or delivery before numbering")
				}
			})
			if err := editSummary(ctx, view, ws, "install before numbering", nil); err != nil {
				t.Fatal(err)
			}
			if committed != 1 || sequenced != 1 || published != 1 || f.db.dialect != "sqlite" && numbering == 0 {
				t.Fatalf("committed=%d numbering=%d sequenced=%d published=%d", committed, numbering, sequenced, published)
			}
		})
	}
}

// A slower publisher can deliver after the next writer. The installed
// project and cursor must still reflect the order of the two SQL commits.
func TestProjectScopedSummaryDeliveryOverlap(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	var cursors []int64
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type != "project.updated" || e.AggregateID != summaryProjectID {
			t.Error("unexpected publication")
		}
		// The second edit publishes first. Its source cannot also
		// acknowledge the delayed notification of the displaced edit.
		if view.InstalledProjectEvent(ws, e.ID) != (len(cursors) == 0) {
			t.Error("receipt followed event delivery order")
		}
		cursors = append(cursors, f.DomainEventSeq(t.Context(), e.ID))
	})
	nested := false
	f.db.commitHooks.Store(&commitHooks{afterSequence: func(tx *sqlTx) {
		if nested || tx.metadataCommitStamps[ws] == nil {
			return
		}
		nested = true
		if !view.writeMu.TryLock() {
			t.Error("completed install still blocks the next writer")
			return
		}
		view.writeMu.Unlock()
		err := editSummary(summaryEditContext(t.Context(), f.data.Viewer), view, ws, "second", func(data *domain.Bootstrap) error {
			if data.Projects[0].Summary != "first" {
				t.Error("next callback missed first edit")
			}
			return nil
		})
		if err != nil {
			t.Errorf("nested edit: %v", err)
		}
	}})
	defer f.db.commitHooks.Store(nil)
	if err := editSummary(summaryEditContext(t.Context(), f.data.Viewer), view, ws, "first", nil); err != nil {
		t.Fatal(err)
	}
	if !nested || len(cursors) != 2 || cursors[1] <= 0 || cursors[0] != cursors[1]+1 {
		t.Fatalf("unexpected delivery cursors %v", cursors)
	}
	if documentPointStoredProject(t, f, summaryProjectID).Summary != "second" {
		t.Fatal("lost nested edit")
	}
	coldIncrementalAssertExact(t, f, view, ws, "after both deliveries")
}
