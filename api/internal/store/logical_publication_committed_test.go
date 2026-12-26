package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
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

func TestStandaloneUnknownCommitStamp(t *testing.T) {
	for _, mode := range []string{"rollback", "landed", "peer rollback", "peer landed"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			coordinated := strings.HasPrefix(mode, "peer")
			rollback := strings.HasSuffix(mode, "rollback")
			if coordinated {
				f.SetWorkspaceCoordinator(retryCoordinator{})
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			prepareMetadataShards(t, ctx, f.db, ws)
			if err := f.ReloadWorkspace(ctx, ws); err != nil {
				t.Fatal(err)
			}
			base, err := readMetadataStamp(ctx, f.db, ws)
			if err != nil {
				t.Fatal(err)
			}
			first, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer first.Tx.Rollback()
			first.queueCacheRevision(ws, cacheKindMetadata)
			lost := func(tx *sqlTx) error {
				if rollback {
					if err := tx.Tx.Rollback(); err != nil {
						t.Fatal(err)
					}
				}
				return errors.New("missing commit reply")
			}
			hooks := &commitHooks{metadataShard: func(*sqlTx, string) int { return 3 }, commitSQL: lost}
			if !rollback && f.dialect == "sqlite" {
				// The serialized writer finishes before the next writer can start.
				hooks.commitSQL, hooks.commitAnswer = nil, lost
			}
			old := f.db.commitHooks.Swap(hooks)
			defer f.db.commitHooks.Store(old)
			if err := first.Commit(); !errors.Is(err, ErrCommitOutcomeUnknown) || !f.WorkspaceUnpublished(ws) {
				t.Fatalf("expected unknown commit and pending refresh, got %v", err)
			}
			mark := f.metadataResidency.pending(ws)
			if mark == nil || !mark.open {
				t.Fatal("missing open mark")
			}
			checks := 0
			count := func(*sqlTx, context.CancelFunc) { checks++ }
			if rollback {
				f.db.commitHooks.Store(&commitHooks{beforeMetadataCheck: count})
				edit := func(id string) {
					renameMetadataRecord(t, ctx, f.SQLiteStore, ws, "savedViews", id, true)
					if f.metadataResidency.pending(ws) != mark || f.installedBehind(ws) {
						t.Fatal("exact commit moved the reader's mark")
					}
				}
				edit("ci-view-1")
				edit("ci-view-2")
				probes := 0
				read := WithSQLStatementObserver(ctx, func(q string) {
					if strings.HasPrefix(q, "SELECT "+metadataStampColumns) {
						probes++
						if probes == 1 {
							edit("ci-view-3")
						}
					}
				})
				if err := f.RefreshUnpublishedWorkspace(read, ws); err != nil || probes != 1 || f.WorkspaceUnpublished(ws) {
					t.Fatalf("refresh probes=%d err=%v", probes, err)
				}
				want := 0
				if !coordinated && f.dialect != "sqlite" {
					want = 3
				}
				if checks != want {
					t.Fatalf("post-commit checks=%d want %d", checks, want)
				}
			} else {
				var second *metadataCommitStamp
				f.db.commitHooks.Store(&commitHooks{
					metadataShard:       func(*sqlTx, string) int { return 11 },
					beforeMetadataCheck: count,
					afterMetadataStamps: func(tx *sqlTx) {
						second = tx.metadataCommitStamps[ws]
						if f.dialect == "sqlite" {
							if got := f.metadataResidency.logical[ws].Stamp(); got.revision != base.revision+1 {
								t.Fatalf("writer did not refresh the committed predecessor: %v", got)
							}
						} else {
							if second == nil || second.value.revision != base.revision+1 {
								t.Fatalf("second capture %+v", second)
							}
							if err := first.Tx.Commit(); err != nil {
								t.Fatal(err)
							}
						}
					},
				})
				renameMetadataRecord(t, ctx, f.SQLiteStore, ws, "savedViews", "ci-view-1", true)
				live, err := readMetadataStamp(ctx, f.db, ws)
				if err != nil || live.revision != base.revision+2 || second == nil {
					t.Fatalf("base=%v live=%v capture=%+v err=%v", base, live, second, err)
				}
				if f.dialect != "sqlite" && !coordinated && (!second.behind || checks != 1 || second.local.current(f.SQLiteStore, ws)) {
					t.Fatalf("expected a live comparison and pending installation, got %+v checks=%d", second, checks)
				}
				state, err := f.WorkspacePeerState(ctx, ws)
				if err != nil || state.Current != (f.dialect == "sqlite") || !f.WorkspaceUnpublished(ws) {
					t.Fatalf("publication after delayed commit: %+v %v", state, err)
				}
				f.db.commitHooks.Store(nil)
				if err := f.RefreshUnpublishedWorkspace(ctx, ws); err != nil || f.WorkspaceUnpublished(ws) {
					t.Fatal("refresh after delayed commit", err)
				}
			}
			checks = 0
			f.db.commitHooks.Store(&commitHooks{beforeMetadataCheck: count})
			renameMetadataRecord(t, ctx, f.SQLiteStore, ws, "savedViews", "ci-view-0", true)
			if state, err := f.WorkspacePeerState(ctx, ws); err != nil || !state.Current || checks != 0 {
				t.Fatalf("isolated commit after refresh: state=%+v checks=%d err=%v", state, checks, err)
			}
		})
	}
}

func TestLocalCopyRequiresKnownHistory(t *testing.T) {
	const ws = "workspace"
	for _, scenario := range []string{"untracked", "missing", "unknown", "different", "retired", "reused"} {
		t.Run(scenario, func(t *testing.T) {
			r := newMetadataResidency()
			s := &SQLiteStore{metadataResidency: r, db: &sqlDatabase{}}
			s.db.store = s
			source := &metadataLogicalSource{stamp: copyStamp{"original", 5}}
			r.logical = map[string]*metadataLogicalSource{ws: source}
			if scenario != "untracked" {
				r.localHeads = map[string]localMetadataHead{ws: {minimum: source.Stamp()}}
			}
			switch scenario {
			case "missing":
				delete(r.logical, ws)
			case "unknown":
				source.stamp.revision = -1
			}
			tx := &sqlTx{database: s.db}
			tx.queueCacheRevision(ws, cacheKindMetadata)
			tx.trackLocalMetadata(tx.cacheRevisions, true, false)
			if scenario == "retired" || scenario == "reused" {
				delete(r.logical, ws)
				r.forgetWorkspaceMemos(ws, true)
			}
			if scenario == "reused" {
				r.logical[ws] = &metadataLogicalSource{stamp: copyStamp{"replacement", 1}}
				tx.trackLocalMetadata(tx.cacheRevisions, true, false)
				tx.trackLocalMetadata(tx.cacheRevisions, false, true)
			}
			tx.trackLocalMetadata(tx.cacheRevisions, false, true)
			if scenario == "retired" && len(r.localHeads) != 0 {
				t.Fatal("retained a retired key after the last commit")
			}
			loaded := &metadataLogicalSource{stamp: copyStamp{"original", 6}}
			if scenario == "different" || scenario == "reused" {
				loaded.stamp = copyStamp{"replacement", 1}
			}
			r.logical[ws] = loaded
			if s.localCopyCurrentLocked(ws, loaded) {
				t.Fatal("expected SQL comparison")
			}
		})
	}
}

func TestStandalonePolicyAfterCommit(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ws := f.data.Workspace.URLKey
	if err := f.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	settings := f.workspaces[ws].WorkspaceSettings
	if !f.LocalSessionPolicyCurrent(ws, settings) {
		t.Fatal("expected current policy before commit")
	}
	reopened, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	current := reopened.LocalSessionPolicyCurrent(ws, settings)
	reopened.Close()
	if !current {
		t.Fatal("expected current policy at startup")
	}
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tx.queueCacheRevision(ws, cacheKindMetadata)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if f.LocalSessionPolicyCurrent(ws, settings) {
		t.Fatal("expected SQL until the committed revision is installed")
	}
}

func TestStandaloneWatchedCommitAndRename(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "workspace fixture")
	old := f.data.Workspace
	ws := old.URLKey
	base, err := readMetadataStamp(ctx, f.db, ws)
	if err != nil {
		t.Fatal(err)
	}
	committed, reads := false, 0
	restore := f.SetObservedCommitAnswerForTesting(func() error { committed = true; return nil })
	defer restore()
	write, watch := f.watchMetadataWriteFrom(WithSQLStatementObserver(ctx, func(q string) {
		if committed && q == metadataStampSelectForTest(f.db) {
			reads++
		}
	}), ws, copyRevision{workspaceID: base.workspaceID, revision: base.revision}, true)
	tx, err := f.db.BeginTx(write, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tx.queueCacheRevision(ws, cacheKindMetadata)
	capture := tx.captureMetadataCommitStamp(ws)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !committed || reads != 0 || !watch.exact || watch.next != base.revision+1 {
		t.Fatalf("committed=%v reads=%d exact=%v next=%d", committed, reads, watch.exact, watch.next)
	}
	if f.dialect != "sqlite" && !capture.verified(f.SQLiteStore, ws) {
		t.Fatal("expected isolated publication")
	}
	next := old
	next.URLKey += "-moved"
	slots := uint32(len(f.db.metadataCommits))
	for uint32(sequencingLockKey(next.URLKey))%slots == uint32(sequencingLockKey(ws))%slots {
		next.URLKey += "x"
	}
	if _, err := f.UpdateWorkspace(ctx, ws, next); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := f.UpdateWorkspace(ctx, next.URLKey, old); err != nil {
			t.Error(err)
		}
	}()
	if capture.verified(f.SQLiteStore, ws) || f.InstalledWorkspaceForTesting(ws) {
		t.Fatal("retired key still available for publication")
	}
}

func TestStandalonePublicationCallers(t *testing.T) {
	for _, path := range []string{"scoped", "settings", "summary", "key", "save"} {
		t.Run(path, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			candidates := scalePulseSummaryCandidates(idgen.New("summary-stamp-"), 1, false)
			if path == "summary" {
				scalePulseSummarySeed(t, f, candidates, 0)
			}
			if err := f.ReloadWorkspace(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			commits, reads := 0, 0
			old := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
				if c := tx.metadataCommitStamps[ws]; c != nil {
					commits++
					if c.ownAdvance != 1 || c.behind || path == "save" && !c.recordFenced {
						t.Error("expected one exact metadata commit")
					}
				}
			}})
			defer f.db.commitHooks.Store(old)
			ctx := WithSQLStatementObserver(t.Context(), func(q string) {
				if commits > 0 && q == metadataStampSelectForTest(f.db) {
					reads++
				}
			})
			var err error
			switch path {
			case "scoped":
				err = f.MutateWorkspaceScoped(ctx, ws, "workspace.settings_updated", "", nil, MetadataRecordScope{Fields: []string{"workspaceSettings"}}, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.RestrictFileUploads = !data.WorkspaceSettings.RestrictFileUploads
					return nil
				})
			case "settings":
				id := f.data.Viewer.ID
				err = f.MutateUserSettings(ctx, ws, id, map[string]string{"language": "fr"}, func(data *domain.Bootstrap) error {
					v := data.UserSettings[id]
					v.UserID, v.Language = id, "fr"
					data.UserSettings[id] = v
					return nil
				})
			case "summary":
				err = f.CommitPulseSummaries(ctx, ws, candidates, scalePulseSummaryPrepare)
			case "key":
				err = f.writeAPIKeyUse(ctx, apiKeyUse{workspace: ws, keyID: "ci-key-1", at: time.Now().UTC()})
			case "save":
				const ref = "ci-doc-0"
				ctx = WithMetadataOutputOwner(withMutationAggregateID(ContextWithActor(ctx, f.data.Viewer), ref), func(close func()) bool { t.Cleanup(close); return true })
				profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}}
				_, err = f.writeResidentDocument(ctx, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
					data.Documents[0].Title = "Saved"
					return ref, nil
				}, false, &residentWriteOutcome{})
			}
			if err != nil || commits != 1 || reads != 0 {
				t.Fatalf("commits=%d live stamp reads=%d err=%v", commits, reads, err)
			}
			if state, err := f.WorkspacePeerState(t.Context(), ws); err != nil || !state.Current {
				t.Fatalf("publication: %+v %v", state, err)
			}
		})
	}
}

func TestStandaloneRollbackAfterLostReply(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	if err := f.ReloadWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Tx.Rollback()
	tx.queueCacheRevision(ws, cacheKindMetadata)
	old := f.db.commitHooks.Swap(&commitHooks{commitSQL: func(tx *sqlTx) error {
		if err := tx.Tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		return errors.New("missing commit reply")
	}})
	defer f.db.commitHooks.Store(old)
	if err := tx.Commit(); !errors.Is(err, ErrCommitOutcomeUnknown) || !f.WorkspaceNeedsRefresh(ws) {
		t.Fatalf("lost answer: %v", err)
	}
	f.db.commitHooks.Store(nil)
	if err := f.RefreshUnpublishedWorkspace(ctx, ws); err != nil || f.WorkspaceNeedsRefresh(ws) {
		t.Fatalf("refresh: %v", err)
	}
	checks := 0
	f.db.commitHooks.Store(&commitHooks{beforeMetadataCheck: func(*sqlTx, context.CancelFunc) { checks++ }})
	renameMetadataRecord(t, ctx, f.SQLiteStore, ws, "savedViews", "ci-view-1", true)
	if checks != 0 || f.WorkspaceUnpublished(ws) {
		t.Fatalf("checks=%d, pending=%t", checks, f.WorkspaceUnpublished(ws))
	}
}
