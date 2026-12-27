package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestKeptDocumentSnapshot(t *testing.T) {
	for _, mode := range []string{"control", "before", "swap", "behind", "partial", "peer", "document", "access"} {
		t.Run(mode, func(t *testing.T) {
			f := newKeptIndexFixture(t)
			ctx, s, ws := t.Context(), f.view, f.ws
			const id = "ci-doc-2"
			project := func(view *SQLiteStore) {
				t.Helper()
				if err := editSummary(summaryEditContext(ctx, f.data.Viewer), view, ws, "snapshot summary", nil); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "before" {
				project(s)
			}
			work := s.MetadataWorkUsedForTesting()
			original := s.metadataResidency.logical[ws]
			snap, err := s.BeginIssueReadSnapshot(ctx, ws, &WriteCollections{DocumentDetail: mode != "control"})
			if err != nil {
				t.Fatal(err)
			}
			defer snap.Close()
			var raw []byte
			if err := snap.tx.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", ws, id).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var expected domain.Document
			if err := json.Unmarshal(raw, &expected); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "swap", "control", "access":
				project(s)
				if mode == "access" {
					advanceCommentEpoch(t, ctx, f.scaleFixture)
				}
			case "behind":
				if snap.state.kept == nil || snap.state.kept.source != original {
					t.Fatal("expected a pin before the behind mark")
				}
				original.behind.Store(true)
			case "peer":
				project(coldIncrementalReloadedView(t, f.scaleFixture, ws))
			case "document":
				t.Run("writer", func(t *testing.T) { f.save(t, ctx, s, id, false) })
			case "partial":
				peer := coldIncrementalReloadedView(t, f.scaleFixture, ws)
				project(peer)
				base := s.metadataResidency.logical[ws]
				next, err := base.Transform(ctx, func(_ string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
					return metadataAggregateStoredNode{node}, false, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := next.setPublicationStamp(copyStamp{workspaceID: snap.workspaceID, revision: -1}, peer.metadataResidency.logical[ws].committedStamp(), true, false); err != nil {
					t.Fatal(err)
				}
				s.installLogicalCandidate(ws, next, base, nil)
				if s.metadataResidency.logical[ws] != next || !next.behind.Load() {
					t.Fatal("missing partial swap")
				}
			}

			if mode != "peer" && mode != "before" && mode != "behind" && original == s.metadataResidency.logical[ws] {
				t.Fatal("expected replacement")
			}
			recoverySQL, stampReads := 0, 0
			observed := WithSQLStatementObserver(snap.Context(), func(q string) {
				if strings.HasPrefix(q, "SELECT "+metadataStampColumns+" FROM workspace_states WHERE workspace_key=") {
					stampReads++
				}
				if strings.Contains(q, "FROM workspace_metadata_records") || strings.Contains(q, "FROM workspace_cache_revisions") {
					recoverySQL++
				}
			})
			before := SnapshotRecoveryStatsForTesting()
			read, err := s.BeginDocumentDetailRead(observed, ws, f.data.Viewer.ID, nil, DocumentReadRequest{Ref: id, ReadOnly: true, Versioned: true})
			after := SnapshotRecoveryStatsForTesting()
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			if len(read.Data.Documents) != 1 || read.Data.Documents[0].ID != expected.ID || read.Data.Documents[0].Title != expected.Title || read.Data.Documents[0].Content != expected.Content {
				t.Fatal("answer differs from pinned SQL")
			}
			// Recovery can return the original publication after verifying its
			// stamp in SQL. The pointer alone cannot distinguish it from a pin.
			derived := after["derived"] - before["derived"]
			full := after["fullReads"] - before["fullReads"]
			if mode == "control" || mode == "behind" {
				// An exact publication needs a stamp read but no new derivation.
				exact := int64(0)
				if read.owner.source == original {
					if mode != "control" || original.behind.Load() || original.Stamp() != read.stamp || stampReads != 1 || recoverySQL != 1 {
						t.Fatalf("unexpected publication reuse: stamp reads=%d recovery SQL=%d", stampReads, recoverySQL)
					}
					exact++
				}
				if exact+derived+full != 1 || recoverySQL == 0 {
					t.Fatalf("expected one recovery: exact=%d derived=%d full=%d SQL=%d", exact, derived, full, recoverySQL)
				}
			} else if read.owner.source != original || derived != 0 || full != 0 || recoverySQL != 0 {
				t.Fatalf("original source=%t derived=%d full=%d SQL=%d", read.owner.source == original, derived, full, recoverySQL)
			}
			live, err := snap.End()
			if err != nil {
				t.Fatal(err)
			}
			snap.Close()
			if read.owner.source == nil || len(read.owner.source.fields) == 0 {
				t.Fatal("document outlived its source")
			}
			refs, charged := sourceRefs(original), s.MetadataWorkUsedForTesting()
			read.ReleaseDetailSource()
			if read.owner.source != nil || read.owner.image != nil || charged <= work || s.MetadataWorkUsedForTesting() != charged {
				t.Fatal("delivery must retain only the response work")
			}
			if mode == "swap" && sourceRefs(original) != refs-1 {
				t.Fatal("retired generation retained through delivery")
			}
			if len(read.Data.Documents) != 1 || read.Data.Documents[0].Content != expected.Content {
				t.Fatal("lost the selected body before delivery")
			}
			if mode == "access" {
				if !errors.Is(snap.Validate(), ErrResourceAccessChanged) || !errors.Is(read.ValidateAuthority(live), ErrResourceAccessChanged) {
					t.Fatal("live authority must refuse the old answer")
				}
			}
			read.Close()
			if got := s.MetadataWorkUsedForTesting(); got != work {
				t.Fatalf("work %d -> %d", work, got)
			}
		})
	}
}

// A reload may replace an exact generation even before the stamp SELECT
// executes. The old generation must already have a reader at this point.
func TestKeptDocumentAtOpen(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	base := view.metadataResidency.logical[ws]
	refs := sourceRefs(base)
	next, err := base.Transform(ctx, func(_ string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		return metadataAggregateStoredNode{node}, false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	swapped := false
	defer func() {
		if !swapped {
			next.Release()
		}
	}()
	if err := next.setPublicationStamp(base.Stamp(), base.Stamp(), false, true); err != nil {
		t.Fatal(err)
	}
	ctx = WithSQLStatementObserver(ctx, func(query string) {
		if swapped || !strings.Contains(query, "m.generation,m.enabled") {
			return
		}
		if sourceRefs(base) != refs+1 || !strings.Contains(query, "record_journal_coverage") {
			t.Fatal("missing reference or coverage check before stamp query")
		}
		swapped = true
		done := make(chan struct{})
		go func() {
			defer close(done)
			view.installLogicalCandidate(ws, next, base, nil)
		}()
		<-done
	})
	snap, err := view.BeginIssueReadSnapshot(ctx, ws, &WriteCollections{DocumentDetail: true})
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if !swapped || view.metadataResidency.logical[ws] != next || snap.state.kept == nil || snap.state.kept.source != base {
		t.Fatal("did not keep the sampled generation across the reload")
	}
	ctx = WithSQLStatementObserver(snap.Context(), func(query string) {
		if strings.Contains(query, "FROM workspace_metadata_records") || strings.Contains(query, "FROM workspace_cache_revisions") {
			t.Error("unexpected recovery statement")
		}
	})
	read, err := view.BeginDocumentDetailRead(ctx, ws, f.data.Viewer.ID, nil, DocumentReadRequest{Ref: "ci-doc-2", ReadOnly: true, Versioned: true})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if read.owner.source != base || len(read.Data.Documents) != 1 || read.Data.Documents[0].Title != "Doc 2" {
		t.Fatal("expected the original document from the sampled generation")
	}
	read.Close()
	snap.Close()
	if got := sourceRefs(base); got != refs-1 {
		t.Fatalf("retired generation refs=%d, want %d", got, refs-1)
	}
}

func TestKeptDocumentLifetime(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	source := view.metadataResidency.logical[ws]
	base, work := sourceRefs(source), view.MetadataWorkUsedForTesting()
	for _, exit := range []string{"open-cancel", "open-panic", "cancel", "return", "error", "load-panic", "retry", "delivery"} {
		t.Run(exit, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			check := func(n int) {
				t.Helper()
				if got := sourceRefs(source); got != base+n {
					t.Fatalf("source refs=%d, want %d", got, base+n)
				}
			}
			hit := false
			defer func() {
				if v := recover(); v != nil {
					if v != "stop" || !strings.HasSuffix(exit, "-panic") {
						panic(v)
					}
				} else if strings.HasSuffix(exit, "-panic") {
					t.Fatal("missing panic")
				}
				if !hit {
					t.Fatal("exit was not reached")
				}
				check(0)
				if got := view.MetadataWorkUsedForTesting(); got != work {
					t.Fatalf("work %d -> %d", work, got)
				}
			}()
			if strings.HasPrefix(exit, "open-") {
				ctx = WithSQLStatementObserver(ctx, func(query string) {
					if strings.Contains(query, "m.generation,m.enabled") {
						check(1)
						hit = true
						if exit == "open-panic" {
							panic("stop")
						}
						cancel()
					}
				})
			}
			open := func() *IssueReadSnapshot {
				t.Helper()
				snap, err := view.BeginIssueReadSnapshot(ctx, ws, &WriteCollections{DocumentDetail: true})
				if exit == "open-cancel" {
					if err == nil {
						snap.Close()
						t.Fatal("opened after cancellation")
					}
					return nil
				}
				if err != nil {
					t.Fatal(err)
				}
				check(1)
				return snap
			}
			snap := open()
			if snap == nil {
				return
			}
			defer snap.Close()
			user := f.data.Viewer.ID
			req := DocumentReadRequest{Ref: "ci-doc-2", ReadOnly: true}
			hit = true
			switch exit {
			case "return":
				return
			case "cancel":
				cancel()
				deadline := time.After(5 * time.Second)
				for sourceRefs(source) != base {
					select {
					case <-deadline:
						t.Fatal("cancellation did not release the snapshot pin")
					case <-time.After(time.Millisecond):
					}
				}
				if read, err := view.BeginDocumentDetailRead(snap.Context(), ws, user, nil, req); err == nil {
					read.Close()
					t.Fatal("read after cancellation")
				}
			case "error", "load-panic":
				hit = false
				observed := WithSQLStatementObserver(snap.Context(), func(query string) {
					if strings.Contains(query, "FROM workspace_memberships") {
						hit = true
						check(2)
						if exit == "load-panic" {
							panic("stop")
						}
					}
				})
				read, err := view.BeginDocumentDetailRead(observed, ws, "missing-user", nil, req)
				if err == nil {
					read.Close()
				}
				if !errors.Is(err, ErrAuthForbidden) {
					t.Fatal("missing user", err)
				}
				check(1)
			case "retry":
				if _, err := snap.End(); err != nil {
					t.Fatal(err)
				}
				check(0)
				snap.Close()
				second := open()
				defer second.Close()
				snap.Close()
				check(1)
			case "delivery":
				var reads []*DocumentRead
				for i := range 2 {
					read, err := view.BeginDocumentDetailRead(snap.Context(), ws, user, nil, req)
					if err != nil {
						t.Fatal(err)
					}
					defer read.Close()
					reads = append(reads, read)
					check(2 + i)
				}
				live, err := snap.End()
				if err != nil {
					t.Fatal(err)
				}
				check(2)
				snap.Close()
				for i, read := range reads {
					if read.owner.source != source || read.ValidateAuthority(live) != nil {
						t.Fatal("invalid delivery")
					}
					read.Close()
					read.Close()
					check(1 - i)
				}
			}
		})
	}
}

func TestKeptDocumentFallback(t *testing.T) {
	for _, mode := range []string{"mismatch", "behind", "marked", "unknown", "gap", "external", "different-workspace"} {
		t.Run(mode, func(t *testing.T) {
			f, s, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			switch mode {
			case "mismatch":
				peer := coldIncrementalReloadedView(t, f, ws)
				if err := editSummary(summaryEditContext(ctx, f.data.Viewer), peer, ws, "new summary", nil); err != nil {
					t.Fatal(err)
				}
				if peer.metadataResidency.logical[ws].Stamp() == s.metadataResidency.logical[ws].Stamp() {
					t.Fatal("missing stamp change")
				}
			case "behind":
				s.metadataResidency.logical[ws].behind.Store(true)
			case "gap":
				if _, err := f.db.ExecContext(ctx, "INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", ws); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if _, err := f.db.ExecContext(ctx, "DELETE FROM record_journal_coverage WHERE workspace_key=?", ws); err != nil {
						t.Error(err)
					}
				}()
				if err := checkRecordJournalCoverage(ctx, f.db, ws); !errors.Is(err, ErrRecordJournalCoverage) {
					t.Fatal("missing coverage gap", err)
				}
			case "external":
				p := documentPointStoredProject(t, f, summaryProjectID)
				p.Summary = "outside edit"
				raw, err := json.Marshal(p)
				if err != nil {
					t.Fatal(err)
				}
				var data any = string(raw)
				if s.dialect == "postgres" {
					data = raw
				}
				if _, err := f.db.DB.ExecContext(ctx, rewriteSQL("UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key=?", s.dialect), data, ws, p.ID); err != nil {
					t.Fatal(err)
				}
				if err := checkRecordJournalCoverage(ctx, f.db, ws); !errors.Is(err, ErrRecordJournalCoverage) {
					t.Fatal("missing coverage gap", err)
				}
			case "marked":
				s.markSaveUnpublished(ws, "", false)
			case "unknown":
				s.metadataResidency.mu.Lock()
				delete(s.metadataResidency.stamps, ws)
				s.metadataResidency.mu.Unlock()
			case "different-workspace":
				if err := f.DeleteWorkspace(ctx, ws); err != nil {
					t.Fatal(err)
				}
				next, err := f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "New workspace", ws, "us")
				if err != nil || next.Workspace.ID == f.data.Workspace.ID {
					t.Fatal("recreate", err)
				}
			}

			checkKeptDocumentFallback(t, f, s, ws, mode)
		})
	}
}

func TestKeptDocumentApplicationCapture(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	if config.Driver != "mysql" {
		t.Skip("MySQL application capture")
	}
	repo := openApplicationFixture(t, config)
	f, view, ws := coldIncrementalSeed(t, seedJournalScaleDatabase(t, repo))
	if view.RecordJournalCapture() != RecordJournalCaptureApplication {
		t.Fatal("missing application capture")
	}
	checkKeptDocumentFallback(t, f, view, ws, "application")
}

// Compare with the same pinned reader without a document hint. Only a
// plausible candidate may add coverage to the existing stamp statement.
func checkKeptDocumentFallback(t *testing.T, f scaleFixture, view *SQLiteStore, ws, mode string) {
	t.Helper()
	source := view.metadataResidency.logical[ws]
	base, work := sourceRefs(source), view.MetadataWorkUsedForTesting()
	candidate := mode == "mismatch" || mode == "gap" || mode == "external" || mode == "different-workspace"
	type counts struct{ open, total int }
	run := func(detail bool) counts {
		t.Helper()
		n, stamp, coverage := 0, 0, 0
		ctx := WithSQLStatementObserver(t.Context(), func(q string) {
			n++
			if strings.Contains(q, "m.generation,m.enabled") {
				stamp++
				if strings.Contains(q, "record_journal_coverage") {
					coverage++
				}
			}
		})
		snap, err := view.BeginIssueReadSnapshot(ctx, ws, &WriteCollections{DocumentDetail: detail})
		if err != nil {
			t.Fatal(err)
		}
		defer snap.Close()
		open := n
		if snap.state.kept != nil || stamp != 1 || (coverage == 1) != (detail && candidate) {
			t.Fatalf("detail=%t kept=%t stamp queries=%d coverage=%d", detail, snap.state.kept != nil, stamp, coverage)
		}
		if mode == "different-workspace" {
			if snap.workspaceID == f.data.Workspace.ID {
				t.Fatal("old workspace identity")
			}
		} else if mode != "external" {
			read, err := view.BeginDocumentDetailRead(snap.Context(), ws, f.data.Viewer.ID, nil, DocumentReadRequest{Ref: "ci-doc-2", ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			if len(read.Data.Documents) != 1 || read.Data.Documents[0].ID != "ci-doc-2" {
				t.Fatal("missing document")
			}
			if (mode == "mismatch" || mode == "behind") && read.owner.source == source {
				t.Fatal("expected snapshot recovery")
			}
		}
		if detail && candidate {
			// The rejected reference is never lent to the document. Even if
			// it becomes the last one, spool cleanup follows connection return.
			atReturn := -1
			release := snap.tx.releaseConn
			snap.tx.releaseConn = func() {
				if release != nil {
					release()
				}
				atReturn = sourceRefs(source)
			}
			beforeEnd := sourceRefs(source)
			if _, err := snap.End(); err != nil {
				t.Fatal(err)
			}
			if atReturn != beforeEnd || sourceRefs(source) != beforeEnd-1 {
				t.Fatalf("rejected source refs before End=%d at return=%d after End=%d", beforeEnd, atReturn, sourceRefs(source))
			}
		}
		return counts{open, n}
	}
	// The first policy read caches row bodies by revision. Reverse the
	// order with an empty row cache so both paths run cold and warm.
	pair := func(detailFirst bool) (counts, counts) {
		t.Helper()
		r := view.metadataResidency
		r.mu.Lock()
		for key, element := range r.cache {
			if key.workspace == ws {
				r.removeCacheEntry(element)
			}
		}
		r.mu.Unlock()
		return run(detailFirst), run(!detailFirst)
	}
	coldControl, warmDetail := pair(false)
	coldDetail, warmControl := pair(true)
	if coldDetail != coldControl || warmDetail != warmControl {
		t.Fatalf("statements open/total: cold detail=%v control=%v, warm detail=%v control=%v", coldDetail, coldControl, warmDetail, warmControl)
	}
	if sourceRefs(source) != base || view.MetadataWorkUsedForTesting() != work {
		t.Fatal("retained work or source")
	}
}

func TestKeptDocumentHistory(t *testing.T) {
	SetResidentImageWaitCapForTesting(t, time.Minute)
	f, view, ws := coldIncrementalFixture(t)
	source := view.metadataResidency.logical[ws]
	image, ok, err := view.metadataResidency.residentImage(t.Context(), ws, source)
	if err != nil || !ok {
		t.Fatal("warm image", err)
	}
	defer metadataLogicalSpoolCounting.Store(metadataLogicalSpoolCounting.Load())
	count := CountMetadataReadsForTesting()
	run := func(detail bool) MetadataReadCounts {
		t.Helper()
		snap, err := view.BeginIssueReadSnapshot(t.Context(), ws, &WriteCollections{DocumentDetail: detail})
		if err != nil {
			t.Fatal(err)
		}
		defer snap.Close()
		if (snap.state.kept != nil) != detail {
			t.Fatal("unexpected source selection")
		}
		before := count()
		read, err := view.BeginDocumentDetailRead(snap.Context(), ws, f.data.Viewer.ID, nil, DocumentReadRequest{Ref: "ci-doc-2", ReadOnly: true, Trash: true, Suffix: true, Summary: true})
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		after := count()
		if read.owner.image != image || !read.owner.residentField("documents").IsValid() || len(read.Data.Documents) != 1 || read.Data.Documents[0].ID != "ci-doc-2" {
			t.Fatal("history summary did not use the warm documents field")
		}
		live, err := snap.End()
		if err != nil {
			t.Fatal(err)
		}
		read.ReleaseDetailSource()
		if read.owner.image != nil || read.owner.source != nil || read.ValidateAuthority(live) != nil || len(read.Data.Documents) != 1 {
			t.Fatal("expected an independently deliverable summary")
		}
		return MetadataReadCounts{SpoolReads: after.SpoolReads - before.SpoolReads, SpoolBytes: after.SpoolBytes - before.SpoolBytes, DecodedBytes: after.DecodedBytes - before.DecodedBytes}
	}
	run(false)
	want := run(false)
	if got := run(true); got.SpoolReads > want.SpoolReads || got.SpoolBytes > want.SpoolBytes || got.DecodedBytes > want.DecodedBytes {
		t.Fatalf("summary reads %+v exceed control %+v", got, want)
	}
}
