package store

import (
	"context"
	"testing"
)

func TestStandaloneEventReceivers(t *testing.T) {
	checkStandaloneWrite(t, 0, 0, func(t *testing.T, f standaloneFixture) func(context.Context) error {
		stamp, err := readMetadataStamp(t.Context(), f.db, f.ws)
		if err != nil {
			t.Fatal(err)
		}
		return func(ctx context.Context) error {
			reach := EventReach{Webhooks: true}
			source, read, err := f.view.readEventReceivers(ctx, stamp, f.ws, reach.fields(), reach, nil)
			if err != nil {
				return err
			}
			defer source.Release()
			if !read["webhooks"] || source.Stamp().workspaceID != stamp.workspaceID {
				t.Fatal("missing receiver input")
			}
			return nil
		}
	})
}
