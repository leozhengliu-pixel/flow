package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

const fencedAttachmentID = "document_fenced_attachment"

func attachmentFenceFixture(t *testing.T) (scaleFixture, *SQLiteStore, string, context.Context) {
	t.Helper()
	f, initial, workspace := coldIncrementalFixture(t)
	return seedAttachmentFence(t, f, initial, workspace)
}

func seedAttachmentFence(t *testing.T, f scaleFixture, initial *SQLiteStore, workspace string) (scaleFixture, *SQLiteStore, string, context.Context) {
	t.Helper()
	// Use the canonical writer to seed both a body and an older attachment.
	err := f.MutateWorkspace(WithColdWork(t.Context(), "attachment fixture"), workspace, "document.created", fencedAttachmentID, nil, func(data *domain.Bootstrap) error {
		at := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)
		data.Documents = append(data.Documents, domain.Document{ID: fencedAttachmentID, SlugID: "attachment-slug", PreviousSlugIDs: []string{"attachment-old"}, Title: "Before", CreatedAt: at, UpdatedAt: at, Content: "unchanged body", Attachments: []domain.Attachment{{ID: "existing", Title: "previous <file>"}}})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := initial.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	return f, initial, workspace, ContextWithActor(t.Context(), f.data.Viewer)
}

func readFencedAttachment(t *testing.T, f scaleFixture, workspace, id string) domain.Document {
	t.Helper()
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var doc domain.Document
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func appendFencedFile(t *testing.T, data *domain.Bootstrap, id string) error {
	t.Helper()
	if len(data.Documents) != 1 || data.Documents[0].Content != "" || data.Documents[0].Revisions != nil {
		t.Fatal("expected one projected header")
	}
	doc := &data.Documents[0]
	doc.Attachments = append(doc.Attachments, domain.Attachment{ID: id})
	doc.MarkUpdated(data.Viewer, time.Now().UTC())
	return nil
}

func TestPointDocumentAttachmentCompetingAppend(t *testing.T) {
	f, view, workspace, ctx := attachmentFenceFixture(t)
	peer := coldIncrementalReloadedView(t, f, workspace)
	var trace WorkspaceReloadTrace
	var callbacks, events int
	var webhook domain.DomainEvent
	var before domain.Document
	view.SetWebhookSink(func(_ string, e domain.DomainEvent) { webhook = e; events++ })
	err := view.AppendDocumentAttachment(WithWorkspaceReloadTrace(ctx, &trace), workspace, fencedAttachmentID, "local", func(data *domain.Bootstrap) error {
		callbacks++
		if callbacks == 1 {
			if err := peer.AppendDocumentAttachment(ctx, workspace, fencedAttachmentID, "peer", func(other *domain.Bootstrap) error { return appendFencedFile(t, other, "peer") }); err != nil {
				t.Fatal(err)
			}
			before = readFencedAttachment(t, f, workspace, fencedAttachmentID)
		}
		return appendFencedFile(t, data, "local")
	})
	if err != nil {
		t.Fatal(err)
	}
	after := readFencedAttachment(t, f, workspace, fencedAttachmentID)
	if callbacks != 2 || events != 1 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 || after.Content != "unchanged body" || len(after.Attachments) != 3 || after.Attachments[1].ID != "peer" || after.Attachments[2].ID != "local" {
		t.Fatalf("callbacks=%d events=%d trace=%+v attachments=%v", callbacks, events, trace, after.Attachments)
	}
	want := aggregatePreviousValues(domain.Bootstrap{Documents: []domain.Document{before}}, domain.Bootstrap{Documents: []domain.Document{after}}, fencedAttachmentID)
	if !bytes.Equal(webhook.PreviousValues, want) || len(want) == 0 {
		t.Fatalf("previous=%s want=%s", webhook.PreviousValues, want)
	}
	var count int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.attachment_created' AND aggregate_id=?`, f.data.Workspace.ID, fencedAttachmentID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("events=%d err=%v", count, err)
	}
}

func TestPointDocumentAttachmentRevokedDuringCallback(t *testing.T) {
	f, view, workspace, ctx := attachmentFenceFixture(t)
	var calls, events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events++ })
	err := view.AppendDocumentAttachment(ctx, workspace, fencedAttachmentID, "forbidden", func(data *domain.Bootstrap) error {
		calls++
		if calls == 1 {
			tx := beginFenceTx(t, f.SQLiteStore)
			if _, err := tx.ExecContext(t.Context(), `UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, f.data.Viewer.ID); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		return appendFencedFile(t, data, "forbidden")
	})
	doc := readFencedAttachment(t, f, workspace, fencedAttachmentID)
	if !errors.Is(err, ErrAuthForbidden) || calls != 1 || events != 0 || len(doc.Attachments) != 1 {
		t.Fatalf("calls=%d events=%d attachments=%v err=%v", calls, events, doc.Attachments, err)
	}
}

func TestPointDocumentAttachmentIDShadowedDuringCallback(t *testing.T) {
	f, view, workspace, ctx := attachmentFenceFixture(t)
	const first = "ci-doc-0"
	var calls, events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.AggregateID != fencedAttachmentID {
			t.Error("lost original reference")
		}
		events++
	})
	err := view.AppendDocumentAttachment(ctx, workspace, fencedAttachmentID, "local", func(data *domain.Bootstrap) error {
		calls++
		if calls == 1 {
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "document slug rename"), workspace, "document.updated", first, nil, func(other *domain.Bootstrap) error {
				for i := range other.Documents {
					if other.Documents[i].ID == first {
						other.Documents[i].SlugID = fencedAttachmentID
						return nil
					}
				}
				return errors.New("missing first document")
			}); err != nil {
				t.Fatal(err)
			}
		}
		return appendFencedFile(t, data, "local")
	})
	if err != nil {
		t.Fatal(err)
	}
	doc := readFencedAttachment(t, f, workspace, fencedAttachmentID)
	nowFirst := readFencedAttachment(t, f, workspace, first)
	if calls != 2 || events != 1 || len(doc.Attachments) != 1 || len(nowFirst.Attachments) != 1 || nowFirst.Attachments[0].ID != "local" {
		t.Fatalf("calls=%d events=%d original=%v first=%v", calls, events, doc.Attachments, nowFirst.Attachments)
	}
}

func TestPointDocumentAttachmentRejectsUnrelatedEdits(t *testing.T) {
	f, view, workspace, ctx := attachmentFenceFixture(t)
	var events int
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
	for _, field := range []string{"id", "permissions", "existing", "attachment ID", "slug", "title"} {
		t.Run(field, func(t *testing.T) {
			err := view.AppendDocumentAttachment(ctx, workspace, fencedAttachmentID, "file", func(data *domain.Bootstrap) error {
				if err := appendFencedFile(t, data, "file"); err != nil {
					return err
				}
				doc := &data.Documents[0]
				switch field {
				case "id":
					doc.ID = "other"
				case "permissions":
					doc.Permissions = append(doc.Permissions, domain.DocumentPermission{Role: "owner"})
				case "existing":
					doc.Attachments[0].Title = "changed"
				case "attachment ID":
					doc.Attachments[1].ID = "other"
				case "slug":
					doc.SlugID = "new slug"
				case "title":
					doc.Title = "different"
				}
				return nil
			})
			if !errors.Is(err, ErrBoundedMetadataCoverage) {
				t.Fatalf("edit accepted: %v", err)
			}
		})
	}
	doc := readFencedAttachment(t, f, workspace, fencedAttachmentID)
	if events != 0 || len(doc.Attachments) != 1 || doc.Attachments[0].Title != "previous <file>" || len(doc.Permissions) != 0 {
		t.Fatalf("events=%d doc=%+v", events, doc)
	}
}

func TestPointDocumentAttachmentSettingsDuringCallback(t *testing.T) {
	f, view, ws, ctx := attachmentFenceFixture(t)
	var calls, events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events++ })
	err := view.AppendDocumentAttachment(ctx, ws, fencedAttachmentID, "file", func(data *domain.Bootstrap) error {
		calls++
		if enabled, present := data.WorkspaceSettings.FeatureFlags["documents"]; present && !enabled {
			return ErrAuthForbidden
		}
		if calls == 1 {
			payload := map[string]any{"featureFlags": map[string]bool{"documents": false}}
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "workspace_preferences.updated", "workspace", payload, func(other *domain.Bootstrap) error {
				other.WorkspaceSettings.FeatureFlags["documents"] = false
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		return appendFencedFile(t, data, "file")
	})
	doc := readFencedAttachment(t, f, ws, fencedAttachmentID)
	if !errors.Is(err, ErrAuthForbidden) || calls != 2 || events != 0 || len(doc.Attachments) != 1 {
		t.Fatalf("calls=%d events=%d attachments=%d err=%v", calls, events, len(doc.Attachments), err)
	}
}

// A READ COMMITTED policy scan can read a newer revision after sampling stamp R.
// Caching that row under R poisons a concurrent REPEATABLE READ snapshot at R.
func TestReadCommittedPolicyReadDoesNotPoisonSharedCache(t *testing.T) {
	f, view, ws, ctx := attachmentFenceFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite transactions use a fixed snapshot")
	}
	setDocumentsFlag := func(enabled bool) {
		t.Helper()
		payload := map[string]any{"featureFlags": map[string]bool{"documents": enabled}}
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "toggle documents flag"), ws, "workspace_preferences.updated", "workspace", payload, func(data *domain.Bootstrap) error {
			if data.WorkspaceSettings.FeatureFlags == nil {
				data.WorkspaceSettings.FeatureFlags = map[string]bool{}
			}
			data.WorkspaceSettings.FeatureFlags["documents"] = enabled
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Advance SQL to revision R with documents disabled while view stays at R-1.
	setDocumentsFlag(false)
	var raced, toggled bool
	snapCtx := WithSQLStatementObserver(t.Context(), func(q string) {
		if raced || !strings.Contains(q, "CASE WHEN LENGTH(data)<=?") || !strings.Contains(q, "FROM workspace_states") {
			return
		}
		raced = true
		attCtx := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if toggled || !strings.Contains(q, "SELECT record_key,collection_order,") || len(args) < 2 || args[1] != "workspaceSettings" {
				return
			}
			toggled = true
			setDocumentsFlag(true)
		})
		if err := view.AppendDocumentAttachment(attCtx, ws, fencedAttachmentID, "race-file", func(data *domain.Bootstrap) error {
			return appendFencedFile(t, data, "race-file")
		}); err != nil {
			t.Errorf("attachment write failed: %v", err)
		}
		setDocumentsFlag(false)
	})
	read, err := view.BeginIssueReadSnapshot(snapCtx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if !raced || !toggled {
		t.Fatalf("race hooks did not fire: raced=%t toggled=%t", raced, toggled)
	}
	meta, ok := view.IssueAccessMetadata(read.Context(), ws)
	if !ok {
		t.Fatal("missing snapshot issue access metadata")
	}
	if _, err := read.End(); err != nil {
		t.Fatal(err)
	}
	if err := read.Validate(); err != nil {
		t.Fatal(err)
	}
	if meta.WorkspaceSettings.FeatureFlags["documents"] {
		t.Fatal("REPEATABLE READ snapshot saw documents=true from cache poisoned under READ COMMITTED")
	}
}
