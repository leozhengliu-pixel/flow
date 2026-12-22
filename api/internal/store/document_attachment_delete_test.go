package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// The document exists at lookup, then disappears before the version query.
// An obsolete lookup must refresh and expose the same missing document as
// a new request. A current lookup without journal coverage must still fail.
func TestPointDocumentAttachmentConcurrentDeletion(t *testing.T) {
	f, view, workspace, ctx := attachmentFenceFixture(t)
	peer := coldIncrementalReloadedView(t, f, workspace)
	var resolved, deleted bool
	var events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "document.attachment_created" {
			events++
		}
	})
	ctx = WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "relation IN ('id','slugId') AND value_hash=? AND record_key<>?") {
			resolved = true
		}
		if resolved && !deleted && strings.HasPrefix(query, "SELECT version,deleted FROM record_versions WHERE ") {
			deleted = true
			projectLinkWrite(t, projectLinkDelete(peer, workspace, fencedAttachmentID, time.Now().UTC()))
		}
	})
	missing := errors.New("attachment target missing")
	err := view.AppendDocumentAttachment(ctx, workspace, fencedAttachmentID, "upload", func(data *domain.Bootstrap) error {
		if len(data.Documents) == 0 {
			return missing
		}
		return appendFencedFile(t, data, "upload")
	})
	if !deleted || !errors.Is(err, missing) || events != 0 {
		t.Fatalf("deleted=%t events=%d err=%v", deleted, events, err)
	}
	var rows int
	if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", workspace, fencedAttachmentID).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("document rows=%d err=%v", rows, err)
	}
}

func TestPointDocumentAttachmentCurrentWithoutVersion(t *testing.T) {
	f, view, workspace, ctx := attachmentFenceFixture(t)
	predicate, args := recordFencePredicate(workspace, []RecordKey{{"documents", fencedAttachmentID}}, f.dialect == "sqlite")
	result, err := f.db.ExecContext(t.Context(), "DELETE FROM record_versions WHERE "+predicate, args...)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("removed versions=%d err=%v", n, err)
	}
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "document.attachment_created" {
			events++
		}
	})
	err = view.AppendDocumentAttachment(ctx, workspace, fencedAttachmentID, "upload", func(data *domain.Bootstrap) error {
		callbacks++
		return appendFencedFile(t, data, "upload")
	})
	if !errors.Is(err, ErrRecordJournalCoverage) || callbacks != 0 || events != 0 {
		t.Fatalf("callbacks=%d published=%d err=%v", callbacks, events, err)
	}
	saved := readFencedAttachment(t, f, workspace, fencedAttachmentID).Attachments
	if len(saved) != 1 || saved[0].ID != "existing" {
		t.Fatalf("changed attachments: %d", len(saved))
	}
}
