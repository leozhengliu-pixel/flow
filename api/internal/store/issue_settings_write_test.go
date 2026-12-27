package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func writeAccountAudit343(ctx context.Context, s *SQLiteStore, ws, id string) error {
	return s.MutateWorkspaceScoped(WithMetadataFields(ctx, "auditLog"), ws, "audit.code_host_account", id, nil, MetadataRecordScope{}, func(data *domain.Bootstrap) error {
		stageAudit(data, "linked", nil)
		return nil
	})
}

func TestIssueSettingsAuditSingleConnection(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	scaleCompleteWorkspaceCatalog(t, f, ws)
	view := coldIncrementalReloadedView(t, f, ws)
	view.SetWebhookSink(func(string, domain.DomainEvent) {})
	view.forgetChatSnapshotFlag(ws)
	defer view.db.SetMaxOpenConns(view.db.Stats().MaxOpenConnections)
	view.db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(ContextWithActor(t.Context(), f.data.Viewer), 10*time.Second)
	defer cancel()
	start, done := make(chan struct{}), make(chan error, 8)
	for i := range 8 {
		go func() {
			<-start
			done <- writeAccountAudit343(ctx, view, ws, fmt.Sprintf("cha_%d", i))
		}()
	}
	close(start)
	for range 8 {
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	rows, err := view.ListAuditEntries(ctx, f.data.Workspace.ID, AuditQuery{ResourceID: "res"})
	if err != nil || len(rows) != 8 {
		t.Fatalf("entries=%d err=%v", len(rows), err)
	}
}

func writeConnection343(ctx context.Context, s *SQLiteStore, ws string) error {
	const field = "integrationConnections"
	scope := MetadataAppendScope{MetadataRecordScope: MetadataRecordScope{Write: []RecordKey{{field, "chat_saved"}}}, AppendKinds: []string{field}}
	return s.MutateWorkspaceAppending(WithMetadataFields(ctx, field), ws, "integration.updated", "chat_saved", nil, scope, func(data *domain.Bootstrap) error {
		for i := range data.IntegrationConnections {
			if data.IntegrationConnections[i].ID == "chat_saved" {
				data.IntegrationConnections[i].Name = "Saved"
				return nil
			}
		}
		data.IntegrationConnections = append(data.IntegrationConnections, domain.IntegrationConnection{ID: "chat_saved", Name: "Saved"})
		return nil
	})
}

func TestIssueSettingsInlineConnection(t *testing.T) {
	for _, shape := range []string{"inline", "duplicate", "large"} {
		f := journalScaleDatabase(t)
		ws := f.data.Workspace.URLKey
		first := domain.IntegrationConnection{ID: "chat_saved", Name: "First"}
		second := domain.IntegrationConnection{ID: "chat_saved", Name: "Second"}
		if shape != "duplicate" {
			second.ID = strings.Repeat("x", 200)
		}
		if shape == "large" {
			first.LastError = strings.Repeat("x", 2<<20)
		}
		ctx := WithColdWork(t.Context(), "inline connection fixture")
		if err := f.MutateWorkspace(WithMetadataFields(ctx, "integrationConnections"), ws, "test.seed", "", nil, func(data *domain.Bootstrap) error {
			data.IntegrationConnections = []domain.IntegrationConnection{first, second}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if inline, err := metadataFieldStoredInline(ctx, f.db, f.dialect, ws, "integrationConnections"); err != nil || !inline {
			t.Fatalf("%s fixture inline=%t err=%v", shape, inline, err)
		}
		scaleCompleteWorkspaceCatalog(t, f, ws)
		view := coldIncrementalReloadedView(t, f, ws)
		locks := 0
		view.coordinator = scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { locks++; return apply() })
		if err := writeConnection343(t.Context(), view, ws); err != nil {
			t.Fatal(err)
		}
		got := scaleColdTeamNative(t, coldIncrementalReloadedView(t, f, ws), ws).IntegrationConnections
		if locks != 1 || len(got) != 2 || got[0].Name != "Saved" || got[0].LastError != first.LastError || got[1].Name != "Second" {
			t.Fatalf("%s locks=%d rows=%d", shape, locks, len(got))
		}
	}
}

func TestIssueSettingsPeerChange(t *testing.T) {
	for _, name := range []string{"audit", "connection"} {
		t.Run(name, func(t *testing.T) {
			f := journalScaleDatabase(t)
			peer, view, ws := coldIncrementalSeed(t, f)
			ctx := ContextWithActor(t.Context(), f.data.Viewer)
			writerPeerChange(t, peer, ws, 1)
			races := 0
			hook := func() {
				if races < 2 {
					races++
					writerPeerChange(t, peer, ws, races+1)
				}
			}
			defer residentReloadBeforeInstall.Store(residentReloadBeforeInstall.Swap(&hook))
			var err error
			switch name {
			case "audit":
				err = writeAccountAudit343(ctx, view, ws, "cha_peer")
			case "connection":
				err = writeConnection343(ctx, view, ws)
			}
			if err != nil || races != 2 {
				t.Fatalf("refresh races=%d err=%v", races, err)
			}
		})
	}
}
