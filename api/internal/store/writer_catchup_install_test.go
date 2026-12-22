package store

import (
	"errors"
	"strings"
	"sync"
	"testing"
)

func TestWriterCatchUpRechecksCoverageAtInstall(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	before, head, _ := view.residentStamp(workspace)
	writerPeerChange(t, peer, workspace, 1)
	publicationChecks := 0
	ctx := WithSQLStatementObserver(t.Context(), func(query string) {
		if strings.HasPrefix(query, "SELECT "+metadataStampColumns+",COALESCE((SELECT MAX(head)") {
			publicationChecks++
		}
	})
	hook := func() {
		if _, err := peer.db.ExecContext(ctx, `INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')`, workspace); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		if _, err := peer.db.ExecContext(t.Context(), `DELETE FROM record_journal_coverage WHERE workspace_key=?`, workspace); err != nil {
			t.Error(err)
		}
	}()
	residentReloadBeforeInstall.Store(&hook)
	defer residentReloadBeforeInstall.Store(nil)
	err := view.RefreshInstalledMetadataSource(ctx, workspace)
	if !errors.Is(err, ErrRecordJournalCoverage) || publicationChecks != 1 {
		t.Fatalf("checks=%d err=%v", publicationChecks, err)
	}
	if stamp, applied, ok := view.residentStamp(workspace); !ok || stamp != before || applied != head {
		t.Fatal("installed a source after coverage was withdrawn")
	}
}

func TestWriterCatchUpFIFO(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	before, _, _ := view.residentStamp(workspace)
	writerPeerChange(t, peer, workspace, 1)
	view.writeMu.Lock()
	release := sync.OnceFunc(view.writeMu.Unlock)
	defer release()
	observed := make(chan copyStamp, 1)
	go func() {
		view.writeMu.Lock()
		stamp, _, _ := view.residentStamp(workspace)
		view.writeMu.Unlock()
		observed <- stamp
	}()
	waitForWriteLockWaiting(t, &view.writeMu.local, 1)
	result := make(chan error, 1)
	go func() {
		result <- view.RefreshInstalledMetadataSource(WithPeerInstall(t.Context()), workspace)
	}()
	waitForWriteLockWaiting(t, &view.writeMu.local, 2)
	release()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if got := <-observed; got != before {
		t.Fatal("a writer refresh jumped ahead of the queued writer")
	}
	coldIncrementalAssertExact(t, peer, view, workspace, "FIFO refresh")
}
