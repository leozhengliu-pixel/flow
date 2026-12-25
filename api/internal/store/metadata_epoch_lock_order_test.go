package store

import (
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestDocumentRestoreLockOrder(t *testing.T) {
	f, view, ws := pointRestoreFixture(t)
	ctx := ContextWithActor(scaleResourceOutputContext(t), f.data.Viewer)
	requireLockOrder(t, f, rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='trash' AND record_key=?", []any{ws, restorePeerEntryID}}, epochRow(f), func() error {
		return view.RestorePortfolioDocument(ctx, ws, restorePeerEntryID, func(data *domain.Bootstrap, doc *domain.Document) error {
			doc.Version++
			data.Documents = []domain.Document{*doc}
			data.Trash = nil
			return nil
		})
	})
}

func TestMetadataDeltaEpochLockOrder(t *testing.T) {
	for _, name := range []string{"root", "removed row", "image row", "image reorder", "image root version", "image insert"} {
		t.Run(name, func(t *testing.T) {
			f, _, ws := lockOrderFixture(t)
			epoch, err := f.AuthzEpoch(t.Context(), f.data.Workspace.ID)
			if err != nil {
				t.Fatal(err)
			}
			ctx := WithExpectedAuthzEpoch(WithColdWork(t.Context(), "lock order fixture"), epoch)
			before := scaleColdTeamNative(t, f.SQLiteStore, ws)
			held := rowLock{"SELECT workspace_key FROM workspace_states WHERE workspace_key=?", []any{ws}}
			if name != "root" {
				held = rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='labels' AND record_key='ci-label-0'", []any{ws}}
			}
			if name == "image root version" {
				held = rowLock{"SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root'", []any{ws}}
			}
			requireLockOrder(t, f, held, epochRow(f), func() error {
				tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
				if err != nil {
					return err
				}
				defer tx.Rollback()
				if err := checkExpectedAuthzEpoch(ctx, tx, f.data.Workspace.ID); err != nil {
					return err
				}

				after := before
				after.Workspace.Name += " changed"
				for i, label := range before.Labels {
					if label.ID == "ci-label-0" {
						after.Labels = append(before.Labels[:i:i], before.Labels[i+1:]...)
						break
					}
				}
				if strings.HasPrefix(name, "image ") {
					after.Workspace = before.Workspace
					switch name {
					case "image reorder":
						after.Labels = slices.Clone(before.Labels)
						slices.Reverse(after.Labels)
					case "image root version":
						after.Labels = nil
					case "image insert":
						// The logical base omits a row already present on the peer.
						before.Labels, after.Labels = after.Labels, before.Labels
					}
					stamp, err := readMetadataStamp(ctx, tx, ws)
					if err != nil {
						return err
					}
					left, err := captureMetadataLogicalSource(ctx, before, stamp)
					if err != nil {
						return err
					}
					defer left.Release()
					right, err := captureMetadataLogicalSource(ctx, after, stamp)
					if err != nil {
						return err
					}
					defer right.Release()
					image, err := f.persistLegacyMetadataImage(ctx, tx, ws, left, right)
					if image != nil {
						image.Release()
					}
					return err
				}
				_, err = f.writeWorkspaceMetadataDelta(ctx, tx, ws, before, &after)
				return err
			})
		})
	}
}

func TestIssueDeleteMetadataLockOrder(t *testing.T) {
	d := newIssueDeleteFixture(t, func(data *domain.Bootstrap) error {
		data.SLAEvents = append(data.SLAEvents, domain.SLAEvent{ID: "sla_event_created_0", IssueID: data.Issues[0].ID, Type: "started", CreatedAt: data.Issues[0].CreatedAt})
		return nil
	})
	f := scaleFixture{d.store, d.data}
	requireLockOrder(t, f, rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='slaEvents' AND record_key='sla_event_created_0'", []any{d.data.Workspace.URLKey}}, epochRow(f), func() error {
		return d.remove(d.ctx, func(data *domain.Bootstrap) error { data.SLAEvents = nil; return nil })
	})
}

func TestMetadataRootBeforeRecord(t *testing.T) {
	f, _, ws := lockOrderFixture(t)
	ctx := WithColdWork(t.Context(), "lock order fixture")
	before := scaleColdTeamNative(t, f.SQLiteStore, ws)
	root := rowLock{"SELECT workspace_key FROM workspace_states WHERE workspace_key=?", []any{ws}}
	label := rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='labels' AND record_key='ci-label-0'", []any{ws}}
	for _, name := range []string{"delta", "full", "image"} {
		t.Run(name, func(t *testing.T) {
			after := cloneBootstrap(before)
			for i := range after.Labels {
				if after.Labels[i].ID == "ci-label-0" {
					after.Labels[i].Name += " edited"
				}
			}
			after.Viewer.Name += " edited"
			requireLockOrder(t, f, root, label, func() error {
				tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
				if err != nil {
					return err
				}
				defer tx.Rollback()
				switch name {
				case "image":
					stamp, err := readMetadataStamp(ctx, tx, ws)
					if err != nil {
						return err
					}
					left, err := captureMetadataLogicalSource(ctx, before, stamp)
					if err != nil {
						return err
					}
					defer left.Release()
					right, err := captureMetadataLogicalSource(ctx, after, stamp)
					if err != nil {
						return err
					}
					defer right.Release()
					image, err := f.persistLegacyMetadataImage(ctx, tx, ws, left, right)
					if image != nil {
						image.Release()
					}
					return err
				case "full":
					raw, err := f.encodeWorkspaceMetadata(after)
					if err != nil {
						return err
					}
					return writeWorkspaceMetadata(ctx, tx, ws, after.Workspace.ID, raw)
				default:
					_, err := f.writeWorkspaceMetadataDelta(ctx, tx, ws, before, &after)
					return err
				}
			})
		})
	}
}
