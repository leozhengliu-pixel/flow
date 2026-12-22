package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestDocumentDetailReadDuringAPIKeyUse(t *testing.T) {
	for _, phase := range []string{"warm", "reloaded", "canonical-recovery"} {
		t.Run(phase, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			workspace, viewer := f.data.Workspace.URLKey, f.data.Viewer
			teamIDs := []string{f.data.Teams[0].ID}
			key := domain.APIKey{ID: "detail-key", CreatorID: viewer.ID, TeamRestriction: "selected", TeamIDs: teamIDs, Scopes: []string{"read"}}
			doc := domain.Document{ID: "detail-document", Creator: viewer, TeamIDs: teamIDs, Content: "Committed body"}
			if err := f.MutateWorkspace(WithColdWork(ctx, "document detail fixture"), workspace, "test.document_detail_seed", doc.ID, nil, func(data *domain.Bootstrap) error {
				data.APIKeys = append(data.APIKeys, key)
				data.Documents = append(data.Documents, doc)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if phase != "warm" {
				if err := f.ReloadWorkspace(ctx, workspace); err != nil {
					t.Fatal(err)
				}
			}
			before, epoch, err := f.accessStampAndEpoch(ctx, workspace)
			if err != nil || epoch == "" {
				t.Fatalf("fixture authorization epoch %q: %v", epoch, err)
			}
			checked := false
			// Read after the usage row commits and before its generation is published.
			f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
				if tx.context().Value(pausedCommitKey{}) == nil {
					return
				}
				checked = true
				after, currentEpoch, err := f.accessStampAndEpoch(ctx, workspace)
				if err != nil || after.revision <= before.revision || currentEpoch != epoch {
					t.Fatalf("usage commit stamp %v -> %v, epoch %q -> %q: %v", before, after, epoch, currentEpoch, err)
				}
				if phase == "canonical-recovery" {
					previous := coldIncrementalDisabled.Swap(true)
					defer coldIncrementalDisabled.Store(previous)
				}
				const readers = 16
				waiting, resume := make(chan struct{}, readers), make(chan struct{})
				var reads sync.WaitGroup
				var reloads atomic.Int64
				decodes := f.WorkspaceMetadataDecodes()
				readCtx := WithAccessChangedReadHookForTesting(ctx, func(attempt int) {
					if attempt == 1 {
						waiting <- struct{}{}
						<-resume
					}
				})
				readCtx = WithSQLStatementObserver(readCtx, func(query string) {
					// Journal repair runs at entry to a shared workspace reload.
					if strings.Contains(query, "OR EXISTS(SELECT 1 FROM record_journal_dirty WHERE workspace_key=w.workspace_key)") {
						reloads.Add(1)
					}
				})
				for range readers {
					reads.Go(func() {
						read, err := f.BeginDocumentDetailRead(readCtx, workspace, viewer.ID, &key, DocumentReadRequest{Ref: doc.ID, ReadOnly: true})
						if err != nil {
							t.Errorf("read during usage publication: %v", err)
							return
						}
						defer read.Close()
						docs := read.Data.Documents
						if len(docs) != 1 || docs[0].ID != doc.ID || docs[0].Content != doc.Content {
							t.Error("read did not return the visible document and its body")
						}
					})
				}
				// Make every reader encounter the stale generation before any
				// reader is allowed to refresh it.
			waitForReads:
				for range readers {
					select {
					case <-waiting:
					case <-ctx.Done():
						t.Error("readers did not reach recovery", ctx.Err())
						break waitForReads
					}
				}
				close(resume)
				reads.Wait()
				if actual := reloads.Load(); actual != 0 {
					t.Fatalf("read-side workspace reloads = %d, want 0", actual)
				}
				if f.WorkspaceMetadataDecodes() != decodes {
					t.Fatal("bounded detail recovery decoded the full workspace")
				}
				if phase != "canonical-recovery" && !f.residentPeerSourceCurrent(workspace, after) {
					t.Fatal("detail readers did not share an incremental refresh")
				}
				if f.MetadataWorkUsedForTesting() != 0 {
					t.Fatal("read leaked admitted metadata work")
				}
			}})
			defer f.db.commitHooks.Store(nil)
			writeCtx := context.WithValue(ctx, pausedCommitKey{}, true)
			if err := f.writeAPIKeyUse(writeCtx, apiKeyUse{workspace: workspace, keyID: key.ID, at: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			if !checked {
				t.Fatal("usage commit did not reach the read check")
			}
		})
	}
}

func TestDocumentDetailPinnedReaderBinding(t *testing.T) {
	cfg := journalScaleDatabaseConfig(t)
	cfg.MaxOpenConns = 1
	f := openJournalScaleDatabase(t, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	workspace, user := f.data.Workspace.URLKey, f.data.Viewer
	doc := domain.Document{ID: "detail-pinned", Creator: user, Content: "pinned document"}
	if err := f.MutateWorkspace(WithColdWork(ctx, "document detail fixture"), workspace, "test.document_detail_seed", doc.ID, nil, func(data *domain.Bootstrap) error {
		data.Documents = append(data.Documents, doc)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	owner, err := f.BeginIssueReadSnapshot(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	req := DocumentReadRequest{Ref: doc.ID, ReadOnly: true}
	pinned := owner.Context()
	binding := pinned.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	held := pinned.Value(workspaceReadKey{}).(workspaceRead)
	held.reader = &sqlTx{database: f.db}
	binding.stamp.revision++
	reject := func(ctx context.Context, ws string, who string, want error) {
		t.Helper()
		read, err := f.BeginDocumentDetailRead(ctx, ws, who, nil, req)
		if read != nil {
			read.Close()
		}
		if read != nil || !errors.Is(err, want) {
			t.Fatalf("invalid binding returned read=%t err=%v", read != nil, err)
		}
	}
	reject(context.WithValue(pinned, workspaceReadKey{}, held), workspace, user.ID, ErrPeerSnapshotRequired)
	reject(context.WithValue(pinned, issueRecordSQLSnapshotKey{}, binding), workspace, user.ID, ErrPeerSnapshotRequired)
	reject(pinned, workspace+"-other", user.ID, ErrPeerSnapshotRequired)
	reject(pinned, "", user.ID, ErrPeerSnapshotRequired)
	reject(pinned, workspace, "", ErrAuthForbidden)
	for range 2 {
		read, err := f.BeginDocumentDetailRead(pinned, workspace, user.ID, nil, req)
		if err != nil {
			t.Fatal(err)
		}
		if read.Origin() != DocumentReadCaller || len(read.Data.Documents) != 1 || read.Data.Documents[0].Content != doc.Content {
			read.Close()
			t.Fatal("detail escaped the caller snapshot")
		}
		read.Close()
	}
	if _, err := owner.End(); err != nil {
		t.Fatal(err)
	}
	if err := owner.Validate(); err != nil {
		t.Fatal(err)
	}
}
