package store

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestStandaloneDocumentAttachment(t *testing.T) {
	checkStandaloneWrite(t, 1, 0, func(t *testing.T, f standaloneFixture) func(context.Context) error {
		_, view, ws, _ := seedAttachmentFence(t, f.scaleFixture, f.view, f.ws)
		return func(ctx context.Context) error {
			ctx = WithDocumentAttachmentAuthority(ctx, f.data.Workspace.ID, f.data.Viewer.ID, f.token)
			epoch, err := view.documentBodySocketEpoch(ctx, view.db, ws)
			if err != nil {
				return err
			}
			created, err := view.SessionCreatedAt(ctx, f.token)
			if err != nil {
				return err
			}
			ctx, err = WithAttachmentSessionPolicy(ctx, epoch, created.Add(24*time.Hour))
			if err != nil {
				return err
			}
			const separate = `SELECT m.generation,v.version FROM record_versions v CROSS JOIN record_journal_mode m
			WHERE m.id=1 AND m.enabled=1 AND m.capturing=1 AND v.workspace_key=? AND v.field='documents' AND v.record_key=? AND v.deleted=0`
			check := separate
			if view.dialect == "sqlite" {
				probe, _ := documentIDProbe(ws, fencedAttachmentID)
				check = `SELECT ` + probe + `,` + metadataStampColumns + `,COALESCE(m.generation,''),COALESCE(v.version,0)
			FROM (SELECT ? AS workspace_key) target
			LEFT JOIN workspace_states w ON w.workspace_key=target.workspace_key
			LEFT JOIN record_journal_mode m ON m.id=1 AND m.enabled=1 AND m.capturing=1
			LEFT JOIN record_versions v ON v.workspace_key=target.workspace_key AND v.field='documents' AND v.record_key=? AND v.deleted=0`
			}
			parent := ctx
			var checks atomic.Int64
			ctx = WithSQLStatementObserver(parent, func(query string) {
				observeSQLStatement(parent, query)
				if query == check {
					checks.Add(1)
				} else if query == separate {
					t.Error("unexpected separate SQLite attachment version check")
				}
			})
			defer func() {
				if got := checks.Load(); got != 1 {
					t.Errorf("attachment version checks=%d want 1", got)
				}
			}()
			return view.AppendDocumentAttachment(ctx, ws, fencedAttachmentID, "new-file", func(data *domain.Bootstrap) error { return appendFencedFile(t, data, "new-file") })
		}
	})
}

func TestStandaloneAttachmentApplicationActor(t *testing.T) {
	f := newStandaloneFixture(t)
	if f.dialect != "sqlite" {
		return
	}
	_, view, ws, _ := seedAttachmentFence(t, f.scaleFixture, f.view, f.ws)
	ctx := ContextWithActor(t.Context(), domain.User{ID: "app_attachment"})
	err := view.smallRecordAttempts(ctx, ws, true, sqlitePreparation, func(ctx context.Context, a *smallRecordAttempt) error {
		index, _, _ := metadataLogicalField("documents")
		lookup, err := buildDocumentPointIndex(ctx, a.source.fields[index], nil, nil)
		if err != nil || lookup == nil {
			t.Fatalf("document index: %v", err)
		}
		ordinal, matches := lookup.resolve(fencedAttachmentID)
		if ordinal < 0 || len(matches) != 1 || !a.tx.preparation {
			t.Fatal("expected a unique document in preparation")
		}
		fence, prior, err := a.beginAttachment(ctx, fencedAttachmentID, lookup, ordinal, &sqliteAttachmentStart{store: view, id: fencedAttachmentID})
		if fence != nil || prior != nil {
			t.Fatal("application actor must use the exact image")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
