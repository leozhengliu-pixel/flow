package store

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"time"
)

// Captures become readable after successful SQL commit, before installation.
// A guarded capture is exact only if its final revision check also holds.
type metadataCommitStamp struct {
	value      copyStamp
	ready      bool
	behind     bool
	confirmed  bool
	local      metadataCommitInterval
	base       *copyStamp
	ownAdvance int64
	// Sampled by the attachment check after the journal and revisions
	// have flushed. Only read-only checks remain before COMMIT.
	sqliteAttachmentStamp *copyStamp
	// A save or key use whose copy needs a refresh on an unknown outcome.
	saveCatchUp       *SQLiteStore
	keyUseWorkspaceID string
	// For a write fenced independently by record and policy, only the
	// publication (not the transaction) depends on a contiguous revision.
	recordFenced bool
	missedPeer   bool
	editor       *residentDocumentEdit
	predecessor  *metadataLogicalSource
	// The MySQL full workflow writer also uses this transaction-local
	// workspace entry to remember its earlier history range lock.
	mysqlWorkflowHistoryLocked bool
}

func (capture *metadataCommitStamp) result() (copyStamp, bool) {
	if !capture.ready {
		return copyStamp{}, false
	}
	return capture.value, true
}

func (tx *sqlTx) captureMetadataCommitStamp(workspace string) *metadataCommitStamp {
	if tx.metadataCommitStamps == nil {
		tx.metadataCommitStamps = map[string]*metadataCommitStamp{}
	}
	if capture := tx.metadataCommitStamps[workspace]; capture != nil {
		return capture
	}
	capture := &metadataCommitStamp{}
	tx.metadataCommitStamps[workspace] = capture
	return capture
}

func (tx *sqlTx) captureMetadataCommitStampFrom(workspace string, base copyStamp) *metadataCommitStamp {
	capture := tx.captureMetadataCommitStamp(workspace)
	capture.base = &base
	return capture
}

func (tx *sqlTx) readMetadataCommitStamps() error {
	workspaces := make([]string, 0, len(tx.metadataCommitStamps))
	for workspace := range tx.metadataCommitStamps {
		workspaces = append(workspaces, workspace)
	}
	slices.Sort(workspaces)
	for _, workspace := range workspaces {
		capture := tx.metadataCommitStamps[workspace]
		var stamp copyStamp
		if capture.sqliteAttachmentStamp != nil {
			stamp = *capture.sqliteAttachmentStamp
		} else {
			var err error
			stamp, err = readMetadataStamp(tx.context(), tx, workspace)
			if err != nil {
				return err
			}
		}
		if capture.base != nil && capture.recordFenced && stamp.workspaceID == capture.base.workspaceID &&
			stamp.revision >= capture.base.revision+capture.ownAdvance {
			capture.missedPeer = stamp.revision != capture.base.revision+capture.ownAdvance
		} else if capture.base != nil && (stamp.workspaceID != capture.base.workspaceID || stamp.revision != capture.base.revision+capture.ownAdvance) {
			return fmt.Errorf("%w: logical base %d, final queued advance %d, observed %d", ErrConcurrentWrite, capture.base.revision, capture.ownAdvance, stamp.revision)
		}
		capture.value = stamp
		if capture.missedPeer && capture.editor != nil {
			capture.editor.pinSavePredecessor(capture)
		}
	}
	return nil
}

type metadataCommitInterval struct {
	workspace string
	slot      *atomic.Uint64
	start     uint64
}

const metadataCommitDone = 1<<32 - 1

// Low bits count active commits, high bits count finishes. The later starter
// sees the earlier one active. The earlier starter sees either the other
// still active at finish or its finish counted, even if it ran entirely inside.
// Sharing a slot across workspaces can only request an extra check.
func (c metadataCommitInterval) finish() bool {
	end := c.slot.Add(metadataCommitDone)
	return uint32(c.start) != 1 || end != c.start+metadataCommitDone
}

// A read-committed stamp sampled inside an isolated commit includes all
// earlier local commits. Keep the SQL check for a later slot change, even
// if it was a collision with another workspace. Only the database owner
// can rely on its intervals. A shared view may follow a different writer.
func (c metadataCommitInterval) current(s *SQLiteStore, workspace string) bool {
	return c.slot != nil && c.workspace == workspace && s.db.store == s && s.coordinator == nil &&
		c.slot.Load() == c.start+metadataCommitDone
}

func (capture *metadataCommitStamp) verified(s *SQLiteStore, workspace string) bool {
	return capture.confirmed || capture.local.current(s, workspace)
}

func (tx *sqlTx) checkCommittedMetadata(workspace string, capture *metadataCommitStamp) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(tx.context()), time.Second)
	defer cancel()
	if h := tx.hooks(); h != nil && h.beforeMetadataCheck != nil {
		h.beforeMetadataCheck(tx, cancel)
	}
	var live copyStamp
	var err error
	if capture.predecessor != nil {
		var gaps int
		var epoch string
		live, epoch, err = capture.editor.store.readAccessStamp(ctx, tx.database, workspace, &gaps)
		if err != nil || gaps != 0 || epoch != capture.editor.authzEpoch {
			capture.behind = true
			return
		}
	} else {
		live, err = readMetadataStamp(ctx, tx.database, workspace)
	}
	capture.behind = err != nil || live != capture.value
	if err == nil && live.workspaceID == capture.value.workspaceID {
		capture.value = live
		capture.confirmed = true
	}
}
