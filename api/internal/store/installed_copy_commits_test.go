package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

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
	for _, writer := range []struct {
		name string
		run  func(*testing.T, context.Context, *keptIndexFixture) error
	}{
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
	} {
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
