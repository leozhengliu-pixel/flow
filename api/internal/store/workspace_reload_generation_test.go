package store

import "testing"

func TestWorkspaceReloadGenerationTrace(t *testing.T) {
	t.Run("generation", func(t *testing.T) {
		peer, view, ws := coldIncrementalFixture(t)
		writerPeerChange(t, peer, ws, 1)
		ctx := t.Context()
		var original string
		if err := peer.db.QueryRowContext(ctx, "SELECT generation FROM record_journal_mode WHERE id=1").Scan(&original); err != nil {
			t.Fatal(err)
		}
		const update = "UPDATE record_journal_mode SET generation=? WHERE id=1"
		const next = "rjg-reload-trace"
		if _, err := peer.db.ExecContext(ctx, update, next); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := peer.db.ExecContext(ctx, update, original); err != nil {
				t.Error(err)
			}
		}()
		var trace WorkspaceReloadTrace
		err := view.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &trace), ws)
		if err != nil || trace.Fallback != "generation" || trace.DeltaAttempts != 1 || trace.FullAttempts != 1 {
			t.Fatalf("trace=%+v err=%v", trace, err)
		}
		known, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws})
		if !ok {
			t.Fatal("missing recovered directory")
		}
		defer known.source.Release()
		if known.state.generation != next {
			t.Fatal("recovered directory still uses the old journal generation")
		}
		coldIncrementalAssertExact(t, peer, view, ws, "journal generation changed")
	})
	t.Run("inexact", func(t *testing.T) {
		peer, view, ws, source := fenceFixture(t)
		// Model a previous publication without a collection manifest.
		// Keep the installed source and its journal generation intact.
		prior := *source.fenceState.Load()
		if !prior.manifestRows {
			t.Fatal("expected a stored collection manifest")
		}
		prior.manifestRows, prior.manifest = false, nil
		key := coldLabelCacheKey{view.metadataResidency, ws}
		rememberInstalledPublication(key, source, &prior)
		writerPeerChange(t, peer, ws, 1)

		var trace WorkspaceReloadTrace
		err := view.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(t.Context()), &trace), ws)
		if err != nil || trace.Fallback != "inexact" || trace.DeltaAttempts != 1 || trace.FullAttempts != 1 {
			t.Fatalf("trace=%+v err=%v", trace, err)
		}
		known, ok := knownColdPublication(key)
		if !ok {
			t.Fatal("missing recovered directory")
		}
		defer known.source.Release()
		if !known.state.manifestRows || known.state.generation != prior.generation {
			t.Fatal("expected manifest recovery within the same journal generation")
		}
		coldIncrementalAssertExact(t, peer, view, ws, "manifest presence changed")
	})
}

func TestWriterCatchUpManifestChange(t *testing.T) {
	peer, view, ws, source := fenceFixture(t)
	prior := *source.fenceState.Load()
	if !prior.manifestRows {
		t.Fatal("expected a stored collection manifest")
	}
	prior.manifestRows, prior.manifest = false, nil
	rememberInstalledPublication(coldLabelCacheKey{view.metadataResidency, ws}, source, &prior)
	writerPeerChange(t, peer, ws, 1)

	var trace WorkspaceReloadTrace
	err := view.RefreshInstalledMetadataSource(WithWorkspaceReloadTrace(t.Context(), &trace), ws)
	if err != nil || trace.DeltaAttempts != 1 || trace.FullAttempts != 1 || trace.LockedReload != 0 {
		t.Fatalf("trace=%+v err=%v", trace, err)
	}
	coldIncrementalAssertExact(t, peer, view, ws, "writer after manifest change")
}
