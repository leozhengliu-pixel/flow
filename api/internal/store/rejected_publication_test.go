package store

import (
	"fmt"
	"testing"
)

func TestRejectedPublicationKeepsBase(t *testing.T) {
	for _, mode := range []string{"released", "retained"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			peer, view, ws := coldIncrementalFixture(t)
			key := coldLabelCacheKey{view.metadataResidency, ws}
			change := func(n int) {
				t.Helper()
				raw := fmt.Appendf(nil, `{"id":"ci-key-1","name":"Peer %d","prefix":"flw_1","scopes":["read"],"teamIds":[]}`, n)
				if _, err := peer.db.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key='ci-key-1'", raw, ws); err != nil {
					t.Fatal(err)
				}
			}
			known, ok := knownColdPublication(key)
			if !ok {
				t.Fatal("missing initial base")
			}
			defer known.source.Release()
			change(1)
			p, err := view.prepareColdPublication(ctx, &coldPublishBase{workspace: ws, source: known.source, state: known.state})
			if err != nil || p == nil {
				t.Fatal("prepare", err)
			}
			defer p.close()
			if mode == "retained" {
				if err := p.source.Retain(); err != nil {
					t.Fatal(err)
				}
				defer p.source.Release()
			}
			change(2)
			if err := view.ReloadWorkspace(ctx, ws); err != nil {
				t.Fatal(err)
			}
			winner, ok := knownColdPublication(key)
			if !ok || !metadataStampPrecedes(p.state.stamp, winner.state.stamp) {
				t.Fatal("expected newer publication")
			}
			defer winner.source.Release()
			// Reproduce the final swap losing to a newer installation.
			view.writeMu.Lock()
			err = p.install(view, ws, nil)
			view.writeMu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			got, ok := knownColdPublication(key)
			if !ok {
				t.Fatal("rejected source removed the valid base")
			}
			defer got.source.Release()
			if got != winner {
				t.Fatal("rejected source displaced the valid base")
			}
			change(3)
			var trace WorkspaceReloadTrace
			if err := view.ReloadWorkspace(WithWorkspaceReloadTrace(ctx, &trace), ws); err != nil || trace.FullAttempts != 0 || trace.DeltaAttempts != 1 {
				t.Fatalf("next reload failed to use delta: %+v %v", trace, err)
			}
			coldIncrementalAssertExact(t, peer, view, ws, "after rejected installation")
		})
	}
}
