package store

import (
	"errors"
	"testing"
)

func TestScaleLiveEventContextRejectsTheSoleHeldConnection(t *testing.T) {
	for _, fixture := range resourceAccessScaleStores(t) {
		s := fixture.SQLiteStore
		s.db.SetMaxOpenConns(1)
		ctx, release, err := s.BeginWorkspaceRead(WithMetadataRecords(t.Context(), MetadataRecordScope{}), fixture.data.Workspace.URLKey)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.LiveEventContext(ctx); !errors.Is(err, ErrRecordJournalUnavailable) {
			release()
			t.Fatalf("sole snapshot allowed a live read: %v", err)
		}
		if _, err := s.RealtimeSourceVersion(ctx, fixture.data.Workspace.URLKey); !errors.Is(err, ErrRecordJournalUnavailable) {
			release()
			t.Fatalf("source version waited on its own snapshot: %v", err)
		}
		release()
		s.db.SetMaxOpenConns(4)
	}
}

func TestScaleLiveEventContextBeforeJournalInitialization(t *testing.T) {
	for _, fixture := range resourceAccessScaleStores(t) {
		s := fixture.SQLiteStore
		s.db.SetMaxOpenConns(1)
		ready := s.db.journalReady.Swap(false)
		t.Cleanup(func() { s.db.journalReady.Store(ready) })
		ctx, release, err := s.BeginWorkspaceRead(WithMetadataRecords(t.Context(), MetadataRecordScope{}), fixture.data.Workspace.URLKey)
		if err != nil {
			t.Fatal(err)
		}
		if live, err := s.LiveEventContext(ctx); err != nil || live != ctx {
			release()
			t.Fatalf("snapshot lost its context before journal initialization: %v", err)
		}
		if _, err := s.RealtimeSourceVersion(ctx, fixture.data.Workspace.URLKey); err != nil {
			release()
			t.Fatalf("source version before journal initialization: %v", err)
		}
		release()
		s.db.SetMaxOpenConns(4)
	}
}
