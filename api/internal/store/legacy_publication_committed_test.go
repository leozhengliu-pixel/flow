package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A candidate cannot claim a prefix based solely on the transaction's
// precommit sum. Change the live sum before Install to exercise the same
// conservative check without relying on random revision shard selection.
func TestLegacyPublicationCommittedStamp(t *testing.T) {
	for _, mode := range []string{"current", "peer", "cancel", "occupied", "serialized"} {
		t.Run(mode, func(t *testing.T) {
			f := legacyPublicationSetup(t, true)
			if mode == "serialized" && f.view.dialect != "sqlite" {
				return
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reads := 0
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				if strings.HasPrefix(query, "SELECT "+metadataStampColumns) {
					reads++
				}
			})
			candidate, _ := legacyPublicationCandidate(t, f)
			f.view.writeMu.Lock()
			defer f.view.writeMu.Unlock()
			tx := legacyActorWriteBegin(t, f.f)
			actor := legacyPublicationActor(f)
			image, err := f.view.persistLegacyActorImage(t.Context(), tx, f.workspace, f.prior, &actor)
			if err != nil {
				candidate.Release()
				t.Fatal(err)
			}
			image.Close()
			tx.queueCacheRevision(f.workspace, cacheKindMetadata)
			publication, err := f.view.prepareLegacyResidentPublication(ctx, tx, f.workspace, candidate, f.base, true, false)
			if err != nil {
				candidate.Release()
				t.Fatal(err)
			}
			defer publication.Close()
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			final, ready := publication.publication.capture.result()
			if !ready || final.revision <= f.base.revision {
				t.Fatal("missing committed stamp", final)
			}
			// Exercise the post-commit decision on the isolated SQLite view too.
			// SQL translation still belongs to the actual database driver.
			if f.view.dialect == "sqlite" && mode != "serialized" {
				f.view.dialect = "postgres"
				defer func() { f.view.dialect = "sqlite" }()
			}
			switch mode {
			case "peer":
				peer := legacyActorWriteBegin(t, f.f)
				peer.queueCacheRevision(f.workspace, cacheKindMetadata)
				if err := peer.Commit(); err != nil {
					t.Fatal(err)
				}
			case "cancel":
				cancel()
			case "occupied":
				pool := f.f.db.queryPool(ctx, "SELECT "+metadataStampColumns)
				defer pool.SetMaxOpenConns(pool.Stats().MaxOpenConnections)
				pool.SetMaxOpenConns(1)
				conn, err := pool.Conn(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				timer := time.AfterFunc(2*time.Second, cancel)
				defer timer.Stop()
			}
			reads = 0
			if err := publication.Install(); err != nil {
				t.Fatal("committed mutation reported failure", err)
			}
			if mode == "occupied" && ctx.Err() != nil {
				t.Fatal("post-commit check blocked behind an occupied pool")
			}
			policy, _, _ := f.view.residentStamp(f.workspace)
			got, err := f.view.retainMetadataLogicalSource(t.Context(), f.workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer got.Release()
			if got.committedStamp() != final {
				t.Fatal("lost commit ordering")
			}
			if mode == "serialized" || mode == "current" {
				if got.behind.Load() || got.Stamp() != final || policy != final || mode == "serialized" && reads != 0 || mode == "current" && reads != 1 {
					t.Fatalf("clean commit lost precision: stamp=%v policy=%v reads=%d", got.Stamp(), policy, reads)
				}
			} else if !got.behind.Load() || got.Stamp().revision >= 0 || policy.revision >= 0 {
				t.Fatalf("unproven publication: stamp=%v policy=%v behind=%v reads=%d", got.Stamp(), policy, got.behind.Load(), reads)
			}
		})
	}
}

// Two independent transactions can certify the same precommit sum. Keep
// this test at the physical shard layer so no event-numbering lock or
// random shard selection can accidentally serialize the two connections.
func TestMetadataShardPrefixCollision(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires concurrent SQL writers")
	}
	f := journalScaleDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ws := f.data.Workspace.URLKey
	view := coldIncrementalReloadedView(t, f, ws)
	for shard := range 2 {
		if _, err := f.db.ExecContext(ctx, "INSERT INTO workspace_cache_revisions(workspace_key,kind,shard,revision) VALUES(?,?,?,0) ON CONFLICT(workspace_key,kind,shard) DO NOTHING", ws, cacheKindMetadata, shard); err != nil {
			t.Fatal(err)
		}
	}
	base, err := readMetadataStamp(ctx, f.db, ws)
	if err != nil {
		t.Fatal(err)
	}
	read := func(db metadataRowReader) [2]int64 {
		t.Helper()
		var values [2]int64
		for shard := range values {
			if err := db.QueryRowContext(ctx, "SELECT revision FROM workspace_cache_revisions WHERE workspace_key=? AND kind=? AND shard=?", ws, cacheKindMetadata, shard).Scan(&values[shard]); err != nil {
				t.Fatal(err)
			}
		}
		return values
	}
	var writers [2]*sqlTx
	var images [2][2]int64
	for shard := range writers {
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		writers[shard] = tx
		capture := tx.captureMetadataCommitStampFrom(ws, base)
		capture.ownAdvance = 1
		// Match flushCacheRevisions, targeting different existing rows.
		query := "UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind=? AND shard=?"
		if _, err := tx.Tx.ExecContext(ctx, rewriteSQL(query, tx.dialect), ws, cacheKindMetadata, shard); err != nil {
			t.Fatal(err)
		}
		images[shard] = read(tx)
		if err := tx.readMetadataCommitStamps(); err != nil || capture.value.revision != base.revision+1 {
			t.Fatalf("writer %d stamp=%v err=%v", shard, capture.value, err)
		}
	}
	// These transactions have only the physical counter update. Freeze
	// both captures above and expose the second writer's prefix first.
	if err := writers[1].Tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if first := read(f.db); first != images[1] || first == images[0] {
		t.Fatalf("wrong first prefix: committed=%v candidates=%v", first, images)
	}
	prefix, err := readMetadataStamp(ctx, f.db, ws)
	if err != nil {
		t.Fatal(err)
	}
	first, err := captureMetadataLogicalSource(ctx, collectionMetadata(f.data), prefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := writers[0].Tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if final, err := readMetadataStamp(ctx, f.db, ws); err != nil || final.revision != base.revision+2 {
		t.Fatalf("postcommit sum=%v base=%v err=%v", final, base, err)
	}
	second, err := captureMetadataLogicalSource(ctx, collectionMetadata(f.data), prefix)
	if err != nil {
		t.Fatal(err)
	}
	second.stampCommitted(prefix, false, true, false)
	view.installMetadataLogicalSource(ws, second)
	view.installMetadataLogicalSource(ws, first)
	if view.metadataResidency.logical[ws] != second || !view.WorkspaceUnpublished(ws) {
		t.Fatal("equal shard sums must retain the partial copy and require refresh")
	}
	if err := view.RefreshUnpublishedWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	coldIncrementalAssertExact(t, f, view, ws, "equal shard sums")
}
