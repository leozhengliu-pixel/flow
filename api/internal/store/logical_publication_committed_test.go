package store

import (
	"context"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// Cover both an ID using record fencing and a slug using the exact path.
// Advance another shard after commit to force the installer's SQL check
// to disagree with the captured total without relying on shard selection.
func TestAttachmentCommittedStamp(t *testing.T) {
	for _, ref := range []string{fencedAttachmentID, "attachment-old"} {
		t.Run(ref, func(t *testing.T) {
			f, view, ws, ctx := attachmentFenceFixture(t)
			type key struct{}
			calls, commits, reads := 0, 0, 0
			var final copyStamp
			write := WithSQLStatementObserver(context.WithValue(ctx, key{}, true), func(q string) {
				if commits != 0 && strings.HasPrefix(q, "SELECT "+metadataStampColumns) {
					reads++
				}
			})
			f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
				capture := tx.metadataCommitStamps[ws]
				if capture == nil || tx.context().Value(key{}) == nil {
					return
				}
				commits++
				if capture.recordFenced != (ref == fencedAttachmentID) || capture.base == nil || capture.value.revision != capture.base.revision+capture.ownAdvance {
					t.Fatalf("unexpected attachment publication %+v", capture)
				}
				final = capture.value
				if view.dialect == "sqlite" {
					return
				}
				peer, err := f.db.BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer peer.Rollback()
				peer.queueCacheRevision(ws, cacheKindMetadata)
				if err := peer.Commit(); err != nil {
					t.Fatal(err)
				}
			}})
			defer f.db.commitHooks.Store(nil)
			err := view.AppendDocumentAttachment(write, ws, ref, "published", func(data *domain.Bootstrap) error {
				calls++
				return appendFencedFile(t, data, "published")
			})
			if err != nil || calls != 1 || commits != 1 {
				t.Fatalf("calls=%d commits=%d err=%v", calls, commits, err)
			}
			got, err := view.retainMetadataLogicalSource(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			defer got.Release()
			if view.dialect == "sqlite" {
				if got.Stamp() != final || got.behind.Load() || reads != 0 {
					t.Fatalf("serialized publication stamp=%v final=%v reads=%d", got.Stamp(), final, reads)
				}
			} else if !got.behind.Load() || got.Stamp().revision >= 0 || got.committedStamp() != final || reads != 1 {
				t.Fatalf("stamp=%v committed=%v final=%v behind=%v reads=%d", got.Stamp(), got.committedStamp(), final, got.behind.Load(), reads)
			}
			doc := readFencedAttachment(t, f, ws, fencedAttachmentID)
			if len(doc.Attachments) != 2 || doc.Attachments[1].ID != "published" {
				t.Fatal("expected exactly one committed append")
			}
		})
	}
}

func TestStandaloneMetadataCommitStatements(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	if err := f.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	commits, reads := 0, 0
	old := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
		if tx.metadataCommitStamps[ws] != nil {
			commits++
		}
	}})
	defer f.db.commitHooks.Store(old)
	ctx := WithSQLStatementObserver(t.Context(), func(query string) {
		if commits > 0 && query == metadataStampSelectForTest(f.db) {
			reads++
		}
	})
	renameMetadataRecord(t, ctx, f.SQLiteStore, ws, "savedViews", "ci-view-0", true)
	if commits != 1 || reads != 0 {
		t.Errorf("commits=%d live stamp reads=%d", commits, reads)
	}
	if state, err := f.WorkspacePeerState(t.Context(), ws); err != nil || !state.Current {
		t.Fatalf("standalone publication: %+v %v", state, err)
	}
	if f.dialect == "sqlite" {
		return
	}
	// A new commit in the same slot after COMMIT still requires the
	// live comparison, even when the writer saw no overlap at finish.
	f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
		if tx.metadataCommitStamps[ws] == nil {
			return
		}
		other, err := f.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Rollback()
		other.queueCacheRevision(ws, cacheKindMetadata)
		if err := other.Commit(); err != nil {
			t.Fatal(err)
		}
		commits++
	}})
	commits, reads = 0, 0
	renameMetadataRecord(t, ctx, f.SQLiteStore, ws, "savedViews", "ci-view-1", true)
	if commits != 1 || reads != 1 || !f.WorkspaceUnpublished(ws) {
		t.Errorf("intervening commit: commits=%d live stamp reads=%d marked=%v", commits, reads, f.WorkspaceUnpublished(ws))
	}
}
