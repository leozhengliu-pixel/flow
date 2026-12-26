package store

import (
	"context"
	"testing"
)

func TestStandaloneProjectArchive(t *testing.T) {
	checkStandaloneWrite(t, 1, 8, func(t *testing.T, f standaloneFixture) func(context.Context) error {
		_, view, ws, data, now := seedProjectArchive(t, f.scaleFixture, f.ws, 2)
		return func(ctx context.Context) error { return view.ArchiveStaleProjects(ctx, ws, data, now) }
	})
}
