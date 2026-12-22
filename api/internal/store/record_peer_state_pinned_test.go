package store

import (
	"errors"
	"testing"
)

// Exercise real request and installed owners. This regression test uses
// only pre-existing entry points, so it can run before the guard is added.
func TestPinnedReadRejectsInstalledImage(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	view, err := f.BoundedMetadataViewForTesting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	installed, ok, err := view.BeginInstalledMetadataRead(t.Context(), workspace)
	if err != nil || !ok {
		t.Fatalf("live borrow: found=%t err=%v", ok, err)
	}
	defer installed.Close()
	bound, err := installed.Context(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	read, err := view.BeginIssueReadSnapshot(bound, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	ctx := read.Context()
	if data, ok := view.IssueAccessMetadata(ctx, workspace); !ok || data.Workspace.ID != f.data.Workspace.ID {
		t.Fatal("snapshot policy unavailable")
	}
	before := view.MetadataWorkUsedForTesting()
	if _, err := view.WorkspacePeerState(ctx, workspace); !errors.Is(err, ErrPeerSnapshotRequired) {
		t.Fatalf("peer state under snapshot: %v", err)
	}
	if source, err := view.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace); source != nil || !errors.Is(err, ErrPeerSnapshotRequired) {
		if source != nil {
			source.Release()
		}
		t.Errorf("unpinned generation escaped into SQL snapshot: %v", err)
	}
	if child, found, err := view.BeginInstalledMetadataRead(ctx, workspace); child != nil || found || !errors.Is(err, ErrPeerSnapshotRequired) {
		if child != nil {
			child.Close()
		}
		t.Errorf("inherited installed generation escaped into SQL snapshot: found=%t err=%v", found, err)
	}
	if _, err := installed.Context(ctx); !errors.Is(err, ErrPeerSnapshotRequired) {
		t.Errorf("installed owner rebound to SQL snapshot: %v", err)
	}
	if got := view.MetadataWorkUsedForTesting(); got != before {
		t.Fatalf("rejected read changed work usage from %d to %d", before, got)
	}
	live, err := read.End()
	if err != nil {
		t.Fatal(err)
	}
	source, err := view.retainMetadataLogicalSource(live, workspace)
	if err != nil {
		t.Fatal(err)
	}
	source.Release()
}
