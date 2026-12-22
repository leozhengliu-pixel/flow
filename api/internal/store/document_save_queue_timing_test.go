package store

import (
	"context"
	"testing"
	"time"
)

func TestDocumentSaveBuildWait(t *testing.T) {
	_, view, ws := coldIncrementalFixture(t)
	q := &reloadQueueTest{t: t, view: view, ws: ws}
	unlock, err := view.metadataResidency.reloadBuilds.lockContext(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	trace := WorkspaceReloadTrace{BuildWait: time.Hour, DeltaBuild: time.Hour}
	ctx, cancel := context.WithCancel(WithWorkspaceReloadTrace(t.Context(), &trace))
	defer cancel()
	ctx, mutation := newMutationTrace(ctx, time.Now())
	done := make(chan bool, 1)
	go func() { done <- view.refreshDocumentSaveSource(ctx, ws) }()
	for q.members() != 2 {
		select {
		case <-done:
			t.Fatal("refresh never waited")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	if <-done || q.members() != 1 || trace.BuildWait <= time.Hour || trace.DeltaBuild != time.Hour || trace.DeltaAttempts != 0 {
		t.Fatalf("unexpected cancelled wait: %+v", trace)
	}
	if len(mutation.stages) != 0 || len(mutation.attrs) != 4 || mutation.attrs[0] != "save_build_wait_ms" || mutation.attrs[1] != (trace.BuildWait-time.Hour).Milliseconds() || mutation.attrs[2] != "save_delta_ms" || mutation.attrs[3] != int64(0) {
		t.Fatalf("partial or cumulative mutation diagnostics: %v", mutation.attrs)
	}
}
