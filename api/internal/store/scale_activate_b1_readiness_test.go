package store

import (
	"context"
	"testing"
)

func TestScaleUninitializedStoreDoesNotReuseEpochs(t *testing.T) {
	for _, repo := range []*SQLiteStore{nil, {}, {db: &sqlDatabase{}}} {
		if repo.RealtimeEpochsReady() {
			t.Fatal("uninitialized store enabled epoch reuse")
		}
		ctx := context.WithValue(t.Context(), struct{ name string }{"b1-readiness"}, "retained")
		if got, err := repo.LiveEventContext(ctx); err != nil || got != ctx {
			t.Fatalf("unready store changed the context: same=%v err=%v", got == ctx, err)
		}
	}
}
