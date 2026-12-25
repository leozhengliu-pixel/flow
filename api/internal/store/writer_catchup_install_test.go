package store

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"

	"flow/api/internal/domain"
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

// Run a local commit at the last cancellation check, after the delta's
// publication stamp has been read. SQL observers run before the query.
type beforeDeltaSwap struct {
	context.Context
	once  sync.Once
	write func()
}

func (c *beforeDeltaSwap) Err() error {
	caller, _, _, _ := runtime.Caller(1)
	if strings.HasSuffix(runtime.FuncForPC(caller).Name(), "(*SQLiteStore).prepareAndInstallKnown") {
		c.once.Do(c.write)
	}
	return c.Context.Err()
}

func TestWriterCatchUpRetriesDisplacedDelta(t *testing.T) {
	peer, view, ws, actor := attachmentFenceFixture(t)
	writerPeerChange(t, peer, ws, 1)
	var trace WorkspaceReloadTrace
	ctx, release, err := view.metadataResidency.reloadBuilds.acquireReload(WithWorkspaceReloadTrace(t.Context(), &trace), ws, "writer")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	before := residentReloadIncrementals.Load()
	race := &beforeDeltaSwap{Context: ctx, write: func() {
		err := view.AppendDocumentAttachment(actor, ws, fencedAttachmentID, "local", func(data *domain.Bootstrap) error {
			return appendFencedFile(t, data, "local")
		})
		if err != nil || !view.installedBehind(ws) {
			t.Fatal("expected a partial local installation", err)
		}
	}}
	err = view.reloadPublicationInSlot(race, ws, true, false)
	if err != nil || trace.DeltaRaces != 1 || trace.DeltaAttempts != 2 || residentReloadIncrementals.Load()-before != 1 {
		t.Fatalf("trace=%+v err=%v", trace, err)
	}
	coldIncrementalAssertExact(t, peer, view, ws, "writer after competing installation")
}
