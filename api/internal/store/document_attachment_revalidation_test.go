package store

import (
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestPointDocumentAttachmentRecreatedDuringCallback(t *testing.T) {
	f, view, workspace, ctx := attachmentFenceFixture(t)
	peer := coldIncrementalReloadedView(t, f, workspace)
	var trace WorkspaceReloadTrace
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
	err := view.AppendDocumentAttachment(WithWorkspaceReloadTrace(ctx, &trace), workspace, fencedAttachmentID, "file", func(data *domain.Bootstrap) error {
		callbacks++
		if callbacks == 1 {
			projectLinkWrite(t, projectLinkDelete(peer, workspace, fencedAttachmentID, time.Now().UTC()))
			projectLinkWrite(t, projectLinkCreate(peer, workspace, fencedAttachmentID, nil, time.Now().UTC()))
		} else if len(data.Documents) != 1 || len(data.Documents[0].Attachments) != 0 || data.Documents[0].SlugID != fencedAttachmentID {
			t.Fatal("retried callback inherited deleted attachment data")
		}
		return appendFencedFile(t, data, "file")
	})
	if err != nil {
		t.Fatal(err)
	}
	doc := readFencedAttachment(t, f, workspace, fencedAttachmentID)
	if callbacks != 2 || events != 1 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 || doc.Content != "" || len(doc.Attachments) != 1 || doc.Attachments[0].ID != "file" {
		t.Fatalf("callbacks=%d events=%d trace=%+v attachments=%v", callbacks, events, trace, doc.Attachments)
	}
}

func TestPointDocumentAttachmentInheritedRevocation(t *testing.T) {
	f, view, workspace, ctx := attachmentFenceFixture(t)
	const child, parent = "attachment-child", "attachment-parent"
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "attachment team setup"), workspace, "document.updated", fencedAttachmentID, nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: parent, Name: "Parent", Key: "PAR"}, domain.Team{ID: child, Name: "Child", Key: "CHD"})
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		data.TeamSettings[child] = domain.TeamSettings{TeamID: child, ParentTeamID: parent, Access: "public"}
		data.TeamSettings[parent] = domain.TeamSettings{TeamID: parent, Access: "public"}
		for i := range data.Documents {
			if data.Documents[i].ID == fencedAttachmentID {
				data.Documents[i].InheritedTeamIDs = []string{child}
				data.Documents[i].Permissions = []domain.DocumentPermission{{ID: "workspace-editor", DocumentID: fencedAttachmentID, SubjectType: "workspace", Role: "editor"}}
				return nil
			}
		}
		return errors.New("missing document")
	}); err != nil {
		t.Fatal(err)
	}
	tx := beginFenceTx(t, f.SQLiteStore)
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_memberships SET role='member' WHERE workspace_id=? AND user_id=?", f.data.Workspace.ID, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var trace WorkspaceReloadTrace
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
	err := view.AppendDocumentAttachment(WithWorkspaceReloadTrace(ctx, &trace), workspace, fencedAttachmentID, "file", func(data *domain.Bootstrap) error {
		callbacks++
		if len(data.Documents) != 1 || len(data.Documents[0].InheritedTeamIDs) != 1 || data.TeamSettings[child].ParentTeamID != parent {
			t.Fatal("missing inherited team policy")
		}
		if !NewDocumentLinkScope(data.Teams, data.TeamSettings).Open(data.Documents[0], func(string) bool { return false }) {
			return ErrAuthForbidden
		}
		if callbacks == 1 {
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "parent closed"), workspace, "team.updated", parent, nil, func(peer *domain.Bootstrap) error {
				policy := peer.TeamSettings[parent]
				policy.Access = "private"
				peer.TeamSettings[parent] = policy
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		return appendFencedFile(t, data, "file")
	})
	doc := readFencedAttachment(t, f, workspace, fencedAttachmentID)
	if !errors.Is(err, ErrAuthForbidden) || callbacks != 2 || events != 0 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 || len(doc.Attachments) != 1 {
		t.Fatalf("callbacks=%d events=%d trace=%+v err=%v", callbacks, events, trace, err)
	}
}

func TestPointDocumentAttachmentAfterUnrelatedCallbackCommit(t *testing.T) {
	f, view, workspace, ctx := attachmentFenceFixture(t)
	peer := coldIncrementalReloadedView(t, f, workspace)
	var trace WorkspaceReloadTrace
	var calls, events int
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
	err := view.AppendDocumentAttachment(WithWorkspaceReloadTrace(ctx, &trace), workspace, fencedAttachmentID, "file", func(data *domain.Bootstrap) error {
		calls++
		if calls == 1 {
			projectLinkWrite(t, projectLinkCreate(peer, workspace, "document_unrelated", nil, time.Now().UTC()))
		}
		return appendFencedFile(t, data, "file")
	})
	if err != nil {
		t.Fatal(err)
	}
	stamp, err := readMetadataStamp(ctx, f.db, workspace)
	if err != nil || calls != 1 || events != 1 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 || view.residentPeerSourceCurrent(workspace, stamp) {
		t.Fatalf("calls=%d events=%d trace=%+v err=%v", calls, events, trace, err)
	}
}

func TestPointDocumentAttachmentRejectsInPlaceGrantEdit(t *testing.T) {
	f, view, workspace, ctx := attachmentFenceFixture(t)
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "attachment permission fixture"), workspace, "document.updated", fencedAttachmentID, nil, func(data *domain.Bootstrap) error {
		for i := range data.Documents {
			if data.Documents[i].ID == fencedAttachmentID {
				data.Documents[i].Permissions = []domain.DocumentPermission{{ID: "workspace-viewer", DocumentID: fencedAttachmentID, SubjectType: "workspace", Role: "viewer"}}
				return nil
			}
		}
		return errors.New("missing document")
	}); err != nil {
		t.Fatal(err)
	}
	var events int
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
	err := view.AppendDocumentAttachment(ctx, workspace, fencedAttachmentID, "file", func(data *domain.Bootstrap) error {
		if len(data.Documents) != 1 || len(data.Documents[0].Permissions) != 1 {
			t.Fatal("missing ACL")
		}
		data.Documents[0].Permissions[0].Role = "owner"
		return appendFencedFile(t, data, "file")
	})
	doc := readFencedAttachment(t, f, workspace, fencedAttachmentID)
	if !errors.Is(err, ErrBoundedMetadataCoverage) || events != 0 || len(doc.Permissions) != 1 || doc.Permissions[0].Role != "viewer" || len(doc.Attachments) != 1 {
		t.Fatalf("events=%d permissions=%v attachments=%v err=%v", events, doc.Permissions, doc.Attachments, err)
	}
}

func TestPointDocumentAttachmentPreviousSlugRebound(t *testing.T) {
	f, view, workspace, ctx := attachmentFenceFixture(t)
	const ref, other = "attachment-old", "ci-doc-0"
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "attachment alias reassigned"), workspace, "document.updated", other, nil, func(data *domain.Bootstrap) error {
		for i := range data.Documents {
			if data.Documents[i].ID == other {
				data.Documents[i].SlugID = ref
				return nil
			}
		}
		return errors.New("missing alias target")
	}); err != nil {
		t.Fatal(err)
	}
	var events, calls int
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		events++
		if event.AggregateID != ref {
			t.Errorf("aggregate=%q want original reference", event.AggregateID)
		}
	})
	err := view.AppendDocumentAttachment(ctx, workspace, ref, "file", func(data *domain.Bootstrap) error {
		calls++
		if len(data.Documents) != 1 || data.Documents[0].ID != other {
			t.Fatal("old alias won over a current slug")
		}
		return appendFencedFile(t, data, "file")
	})
	if err != nil {
		t.Fatal(err)
	}
	doc := readFencedAttachment(t, f, workspace, other)
	original := readFencedAttachment(t, f, workspace, fencedAttachmentID)
	if events != 1 || calls != 1 || len(doc.Attachments) != 1 || doc.Attachments[0].ID != "file" || len(original.Attachments) != 1 {
		t.Fatalf("events=%d calls=%d target=%v original=%v", events, calls, doc.Attachments, original.Attachments)
	}
}

func TestPointDocumentAttachmentMissingEpoch(t *testing.T) {
	f, view, workspace, ctx := attachmentFenceFixture(t)
	if _, err := f.db.ExecContext(t.Context(), "DELETE FROM workspace_authz_epochs WHERE workspace_id=?", f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
	err := view.AppendDocumentAttachment(ctx, workspace, fencedAttachmentID, "file", func(data *domain.Bootstrap) error {
		callbacks++
		return appendFencedFile(t, data, "file")
	})
	if err != nil {
		t.Fatal(err)
	}
	var epoch int64
	if err := f.db.QueryRowContext(t.Context(), "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?", f.data.Workspace.ID).Scan(&epoch); err != nil || epoch != 0 || callbacks != 1 || events != 1 {
		t.Fatalf("epoch=%d callbacks=%d events=%d err=%v", epoch, callbacks, events, err)
	}
}

func TestPointDocumentAttachmentWorkspaceReused(t *testing.T) {
	f, view, workspace, ctx := attachmentFenceFixture(t)
	// Keep the URL key and document ID identical. Only the installed
	// workspace identity predates the current owner of that URL key.
	source, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	stamp := source.Stamp()
	oldWorkspace := f.data.Workspace
	oldWorkspace.ID = "prior-owner-of-attachment-workspace"
	stamp.workspaceID = oldWorkspace.ID
	old, err := source.Fork(ctx, domain.Bootstrap{Workspace: f.data.Workspace}, domain.Bootstrap{Workspace: oldWorkspace}, MetadataRecordScope{}, stamp)
	if err != nil {
		t.Fatal(err)
	}
	view.installMetadataLogicalSource(workspace, old)
	var callbacks, events int
	view.SetRealtimeSink(func(string, domain.RealtimeEvent) { events++ })
	err = view.AppendDocumentAttachment(ctx, workspace, fencedAttachmentID, "wrong-owner", func(data *domain.Bootstrap) error {
		callbacks++
		return appendFencedFile(t, data, "wrong-owner")
	})
	doc := readFencedAttachment(t, f, workspace, fencedAttachmentID)
	if !errors.Is(err, ErrResourceAccessChanged) || callbacks != 0 || events != 0 || len(doc.Attachments) != 1 {
		t.Fatalf("callbacks=%d events=%d attachments=%d err=%v", callbacks, events, len(doc.Attachments), err)
	}
}
