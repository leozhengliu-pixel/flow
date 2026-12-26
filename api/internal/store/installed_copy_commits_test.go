package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"

	"github.com/alicebob/miniredis/v2"
)

type installedCopyWriter struct {
	name string
	run  func(*testing.T, context.Context, *keptIndexFixture) error
}

func installedCopyWriters() []installedCopyWriter {
	return []installedCopyWriter{
		{"key use", func(_ *testing.T, ctx context.Context, f *keptIndexFixture) error {
			return f.view.writeAPIKeyUse(ctx, apiKeyUse{workspace: f.ws, keyID: "ci-key-0", at: time.Now().UTC()})
		}},
		{"settings", func(_ *testing.T, ctx context.Context, f *keptIndexFixture) error {
			actor := f.data.Viewer
			return f.view.MutateUserSettings(ContextWithActor(ctx, actor), f.ws, actor.ID, map[string]string{"language": "fr"}, func(data *domain.Bootstrap) error {
				v := data.UserSettings[actor.ID]
				v.UserID, v.Language = actor.ID, "fr"
				data.UserSettings[actor.ID] = v
				return nil
			})
		}},
		{"Pulse summary", func(_ *testing.T, ctx context.Context, f *keptIndexFixture) error {
			return f.view.CommitPulseSummaries(ctx, f.ws, []PulseSummaryCandidate{{UserID: f.data.Viewer.ID, Schedule: "daily", End: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}}, scalePulseSummaryPrepare)
		}},
		{"document save", func(t *testing.T, ctx context.Context, f *keptIndexFixture) error {
			return f.trySave(t, ctx, f.view, "ci-doc-1", 1, false, nil, nil)
		}},
		// Nothing to revoke: the transaction counts no commit of its own.
		{"credentials without a change", func(_ *testing.T, ctx context.Context, f *keptIndexFixture) error {
			return f.view.revokeOAuthAccessFamily(ctx, f.ws, "no such family")
		}},
	}
}

// A copy with an exact stamp holds every commit that the stamp counts. A
// document save relies on it. Here a peer adds a project link right before
// each writer commits: the writer's copy must not get the counted revision
// without the link. A project writer is not listed: it holds the row of the
// projects in metadata_catalog_collections until it commits, so the peer waits.
func TestInstalledCopyHoldsCountedCommits(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires concurrent SQL writers")
	}
	const doc = "ci-doc-0"
	for _, writer := range installedCopyWriters() {
		for _, timing := range []string{"before capture", "after capture"} {
			if timing == "after capture" && writer.name == "credentials without a change" {
				continue // No local advance to overlap.
			}
			t.Run(writer.name+"/"+timing, func(t *testing.T) {
				fixture, view, ws := coldIncrementalFixture(t)
				f := &keptIndexFixture{scaleFixture: fixture, ws: ws, view: view}
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				advance := chooseMetadataShards(t, fixture, ws)
				project := documentPointStoredProject(t, fixture, "ci-project-04")
				project.Resources = []domain.ProjectResource{{ID: doc, ProjectID: project.ID, Type: "document", Title: "Doc", PinnedTeamIDs: []string{}}}
				peer := func() (err error) {
					tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
					if err != nil {
						return err
					}
					defer tx.Rollback()
					journalScalePut(t, tx, ws, "projects", project.ID, project)
					return tx.Commit()
				}
				linked := false
				var peerErr error
				hooks := &commitHooks{}
				commitPeer := func() {
					f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) { peerErr = errors.Join(peerErr, advance(ctx, tx, 1)) }})
					peerErr = errors.Join(peerErr, peer())
					f.db.commitHooks.Store(hooks)
				}
				hooks.beforeCommit = func(tx *sqlTx) {
					if tx.metadataCommitStamps[ws] == nil || linked {
						return
					}
					linked = true
					// The peer counts on another shard, so neither waits.
					if tx.cacheRevisions[cacheRevisionKey{ws, cacheKindMetadata}] {
						peerErr = advance(ctx, tx, 0)
						if timing == "after capture" {
							// The forced counter update replaced flushCacheRevisions.
							capture := tx.metadataCommitStamps[ws]
							capture.ownAdvance = 1
							tx.ctx = &saveCommitWindow{Context: tx.ctx, capture: capture, run: commitPeer}
							return
						}
					}
					commitPeer()
				}
				base, err := readMetadataStamp(ctx, f.db, ws)
				if err != nil {
					t.Fatal(err)
				}
				old := f.db.commitHooks.Swap(hooks)
				err = writer.run(t, ctx, f)
				f.db.commitHooks.Store(old)
				if err != nil || peerErr != nil || !linked {
					t.Fatalf("writer %v, peer %v, link stored %t", err, peerErr, linked)
				}
				live, err := readMetadataStamp(ctx, f.db, ws)
				if err != nil {
					t.Fatal(err)
				}
				source, err := view.retainMetadataLogicalSource(ctx, ws)
				if err != nil {
					t.Fatal(err)
				}
				defer source.Release()
				exact := source.Stamp() == live && !source.behind.Load()
				index, err := buildDocumentProjectIndex(ctx, source, nil, nil, false)
				if err != nil || index == nil {
					t.Fatal("no project index", err)
				}
				ordinals := index.resources[doc]
				holds := slices.ContainsFunc(ordinals, func(ordinal int) bool { return index.rows[ordinal].id == project.ID })
				t.Logf("revision %d of %d, exact %t, link %t", source.Stamp().revision, live.revision, exact, holds)
				if timing == "after capture" {
					if live.revision != base.revision+2 {
						t.Fatalf("expected two commits, base %v live %v", base, live)
					}
					if source.Stamp().revision == base.revision+1 && !holds {
						t.Fatal("the intermediate revision must include the peer link")
					}
				}
				if exact && !holds {
					t.Fatal("the installed copy has the revision of the stored link, but not the link")
				}
			})
		}
	}
}

// Count only the live stamp probe after SQL commit, outside the write transaction.
func TestInstalledCopyStampReads(t *testing.T) {
	writers := append(installedCopyWriters(),
		installedCopyWriter{"scoped", func(_ *testing.T, ctx context.Context, f *keptIndexFixture) error {
			return f.view.MutateWorkspaceScoped(ctx, f.ws, "workspace.settings_updated", "", nil, MetadataRecordScope{Fields: []string{"workspaceSettings"}}, func(data *domain.Bootstrap) error {
				data.WorkspaceSettings.RestrictFileUploads = !data.WorkspaceSettings.RestrictFileUploads
				return nil
			})
		}},
		installedCopyWriter{"full", func(_ *testing.T, ctx context.Context, f *keptIndexFixture) error {
			return f.view.withColdFullMutation(ctx, f.ws, "application_policy.updated", nil, func(data *domain.Bootstrap) (string, error) {
				data.Settings["policy-stamp"] = true
				return "", nil
			})
		}},
		installedCopyWriter{"OAuth", func(_ *testing.T, ctx context.Context, f *keptIndexFixture) error {
			return f.view.revokeOAuthAccessFamily(ctx, f.ws, "stamp-family")
		}})
	for _, writer := range writers {
		modes := []string{"alone"}
		if journalScaleDatabaseConfig(t).Driver != "sqlite" && (writer.name == "scoped" || writer.name == "full" || writer.name == "OAuth") {
			modes = append(modes, "overlap")
		}
		for _, mode := range modes {
			t.Run(writer.name+"/"+mode, func(t *testing.T) {
				fixture, view, ws := coldIncrementalFixture(t)
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				// The overlapping commit is another server's: servers sharing a
				// database have a coordinator. One server counts its own commits.
				cache, err := coordination.Open(ctx, coordination.Config{Mode: "standalone", Addrs: []string{miniredis.RunT(t).Addr()}, Prefix: "stamps", ConnectTimeout: time.Second})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					fixture.SetWorkspaceCoordinator(nil)
					_ = cache.Close()
				})
				fixture.SetWorkspaceCoordinator(cache)
				if writer.name == "OAuth" {
					if err := fixture.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "test.stamp_seed", "", nil, func(data *domain.Bootstrap) error {
						data.APIKeys = append(data.APIKeys, domain.APIKey{ID: "stamp-key", RefreshFamilyID: "stamp-family", CreatedAt: time.Now().UTC()})
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					view = coldIncrementalReloadedView(t, fixture, ws)
				}
				base, err := readMetadataStamp(ctx, fixture.db, ws)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "overlap" {
					// Keep a separate counter so the full writer can use its
					// normal queued increment and metadataWrite tracking.
					if _, err := fixture.db.ExecContext(ctx, "INSERT INTO workspace_cache_revisions(workspace_key,kind,shard,revision) VALUES(?,?,?,0)", ws, cacheKindMetadata, cacheRevisionShards); err != nil {
						t.Fatal(err)
					}
				}
				var local *sqlTx
				var peerStamp copyStamp
				hook := &commitHooks{beforeCommit: func(tx *sqlTx) {
					capture := tx.metadataCommitStamps[ws]
					if capture == nil || local != nil {
						return
					}
					local = tx
					if mode == "overlap" {
						tx.ctx = &saveCommitWindow{Context: tx.ctx, capture: capture, run: func() {
							peer, err := fixture.db.BeginTx(ctx, fixture.recordTxOptions())
							if err != nil {
								t.Fatal(err)
							}
							defer peer.Rollback()
							if _, err := peer.ExecContext(ctx, "UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind=? AND shard=?", ws, cacheKindMetadata, cacheRevisionShards); err != nil {
								t.Fatal(err)
							}
							peerStamp, err = readMetadataStamp(ctx, peer, ws)
							if err != nil || peerStamp != capture.value {
								t.Fatalf("peer %v local %v err %v", peerStamp, capture.value, err)
							}
							if err := peer.Commit(); err != nil {
								t.Fatal(err)
							}
						}}
					}
				}}
				old := fixture.db.commitHooks.Swap(hook)
				defer fixture.db.commitHooks.Store(old)
				reads := 0
				write := WithSQLStatementObserver(ctx, func(q string) {
					if local != nil && local.commitStarted && strings.HasPrefix(q, "SELECT "+metadataStampColumns+" FROM workspace_states") {
						reads++
					}
				})
				err = writer.run(t, write, &keptIndexFixture{scaleFixture: fixture, ws: ws, view: view})
				fixture.db.commitHooks.Store(old)
				if err != nil || local == nil || !local.commitStarted {
					t.Fatal("expected a committed transaction", err)
				}
				live, err := readMetadataStamp(ctx, fixture.db, ws)
				if err != nil {
					t.Fatal(err)
				}
				source, err := view.retainMetadataLogicalSource(ctx, ws)
				if err != nil {
					t.Fatal(err)
				}
				defer source.Release()
				if mode == "overlap" {
					if peerStamp.revision != base.revision+1 || live.revision != base.revision+2 || source.Stamp() == peerStamp {
						t.Fatalf("base %v peer %v live %v installed %v", base, peerStamp, live, source.Stamp())
					}
					return
				}
				want := 1
				if view.dialect == "sqlite" || writer.name == "credentials without a change" {
					want = 0
				}
				if reads != want || source.Stamp() != live || source.behind.Load() {
					t.Fatalf("post-commit reads %d want %d, installed %v live %v", reads, want, source.Stamp(), live)
				}
			})
		}
	}
}

func TestInstalledCopyKeyCache(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	cache, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{miniredis.RunT(t).Addr()}, Prefix: "usage", ConnectTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	view.SetWorkspaceCoordinator(cache)
	before := view.metadataCacheGeneration(t.Context(), ws)
	pass, cancel := context.WithCancel(t.Context())
	defer cancel()
	old := f.db.commitHooks.Swap(&commitHooks{afterSequence: func(tx *sqlTx) {
		if tx.metadataCommitStamps[ws] != nil {
			if view.metadataCacheGeneration(t.Context(), ws) != before {
				t.Error("cache drop preceded event numbering")
			}
			cancel()
		}
	}})
	defer f.db.commitHooks.Store(old)
	if err := view.writeAPIKeyUse(pass, apiKeyUse{workspace: ws, keyID: "ci-key-1", at: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if pass.Err() == nil || view.metadataCacheGeneration(t.Context(), ws) != before+1 {
		t.Fatal("cache generation did not advance after the usage pass ended")
	}
}
