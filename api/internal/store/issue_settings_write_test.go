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
			t.Fatalf("%s seed: %v", shape, err)
		}
		if inline, err := metadataFieldStoredInline(ctx, f.db, f.dialect, ws, "integrationConnections"); err != nil || !inline {
			t.Fatalf("%s fixture inline=%t err=%v", shape, inline, err)
		}
		scaleCompleteWorkspaceCatalog(t, f, ws)
		view := coldIncrementalReloadedView(t, f, ws)
		if shape == "large" {
			// Model a 1.5 GiB replica (one quarter for work). The coordinated
			// writer holds 194 MiB alongside the inline selection (>16 MiB),
			// both split images, the inline rewrite (>66 MiB) and its encoder.
			defer view.SetMetadataWorkLimitForTesting(384 << 20)()
		}
		locks, initial := 0, view.MetadataWorkUsedForTesting()
		view.coordinator = scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
			locks++
			if used := view.MetadataWorkUsedForTesting(); used != initial {
				t.Errorf("%s retained %d bytes entering the inline writer", shape, used-initial)
			}
			return apply()
		})
		view.MetadataWorkPeakForTesting()
		err := writeConnection343(t.Context(), view, ws)
		t.Logf("%s metadata work: peak %d, limit %d", shape, view.MetadataWorkPeakForTesting(), view.MetadataWorkLimitForTesting())
		if err != nil {
			t.Fatalf("%s writeConnection343: %v", shape, err)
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

func TestIssueSettingsPublication(t *testing.T) {
	for _, mode := range []string{"audit", "current", "reloaded", "following", "replaced", "behind"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			ctx := ContextWithActor(t.Context(), f.data.Viewer)
			before, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer before.Release()
			if mode == "following" {
				view.SetSaveCatchUpSink(func(string) {}, func() bool { return true })
			}
			installed := before
			if mode == "audit" {
				if err := writeAccountAudit343(ctx, view, ws, "cha_only"); err != nil {
					t.Fatal(err)
				}
			} else {
				seen := false
				prior := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
					capture := tx.metadataCommitStamps[ws]
					if capture == nil || seen {
						return
					}
					seen = true
					if capture.recordFenced || capture.base == nil || *capture.base != before.Stamp() {
						t.Error("connection write needs the strict base stamp")
					}
					switch mode {
					case "behind":
						before.behind.Store(true)
					case "reloaded", "following", "replaced":
						data, stamp := f.data, before.Stamp()
						if mode == "replaced" {
							data.Workspace.ID, stamp.workspaceID = "replacement", "replacement"
						}
						next, err := captureMetadataLogicalSource(ctx, data, stamp)
						if err != nil {
							t.Fatal(err)
						}
						view.installMetadataLogicalSource(ws, next)
						installed = next
					}
				}})
				defer f.db.commitHooks.Store(prior)
				if err := writeConnection343(ctx, view, ws); err != nil || !seen {
					t.Fatalf("connection commit observed=%t err=%v", seen, err)
				}
			}
			got, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer got.Release()
			if mode == "current" {
				if got == before || got.Stamp().workspaceID != before.Stamp().workspaceID || got.Stamp().revision <= before.Stamp().revision || got.behind.Load() {
					t.Fatal("expected an exact connection update")
				}
			} else if got != installed {
				t.Error("unexpected logical publication")
			} else if mode == "audit" {
				if got.behind.Load() {
					t.Error("audit changed the metadata generation")
				}
			} else if mode == "replaced" {
				if got.behind.Load() || view.WorkspaceUnpublished(ws) {
					t.Error("a different workspace was marked for catch-up")
				}
			} else if !got.behind.Load() || !view.WorkspaceUnpublished(ws) {
				t.Error("missing catch-up after the install was declined")
			}
		})
	}
}
