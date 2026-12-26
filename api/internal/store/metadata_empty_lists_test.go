package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Exercise every optional list with record IDs, plus lists encoded as null
// when a callback returns nil. Each writer starts with just the first row.
func metadataListImages(base domain.Bootstrap) (before, empty, added domain.Bootstrap, fields []metadataField) {
	before, empty, added = base, base, base
	for _, field := range persistedMetadataFields() {
		member := reflect.TypeFor[domain.Bootstrap]().Field(field.index)
		if member.Type.Kind() != reflect.Slice || !rebaseableMetadataField(field, member.Type) {
			continue
		}
		target := reflect.ValueOf(&empty).Elem().Field(field.index)
		switch field.name {
		case "threadSubscriptions", "workflowRuns", "webhookFailureEvents":
			target.SetZero()
		default:
			if !strings.Contains(member.Tag.Get("json"), ",omitempty") {
				continue
			}
			target.Set(reflect.MakeSlice(member.Type, 0, 0))
		}
		items := reflect.MakeSlice(member.Type, 2, 2)
		items.Index(0).FieldByName("ID").SetString("first")
		items.Index(1).FieldByName("ID").SetString("second")
		reflect.ValueOf(&before).Elem().Field(field.index).Set(items.Slice3(0, 1, 1))
		reflect.ValueOf(&added).Elem().Field(field.index).Set(items)
		fields = append(fields, field)
	}
	return
}

func TestMetadataEmptyListsKeepPeerRows(t *testing.T) {
	for _, path := range []string{"delta", "bounded", "streamed"} {
		t.Run(path, func(t *testing.T) {
			writer, peer, ws := peerScaleStores(t)
			before, empty, added, fields := metadataListImages(storedState(t, writer, ws))
			writeFullMetadata(t, writer, ws, before)
			root := dumpWorkspaceMetadata(t, writer, ws).root
			stamp, err := readMetadataStamp(t.Context(), writer.db, ws)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, field := range fields {
				names = append(names, field.name)
			}
			inserted := false
			appendRows := func() {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				tx, err := peer.db.BeginTx(ctx, peer.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if _, err := peer.writeWorkspaceMetadataDelta(ctx, tx, ws, before, &added); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				inserted = true
			}
			if writer.dialect == "sqlite" {
				// SQLite serializes writers. Commit the append first.
				appendRows()
			}
			ctx := context.WithValue(t.Context(), inlinePreimageKey{}, stamp)
			rootReads := 0
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if strings.HasPrefix(q, "SELECT workspace_id,data FROM workspace_states") {
					rootReads++
				}
				if _, writesRoot := isLegacyMetadataWriteStatement(q); writesRoot {
					t.Error("list deletion rewrote the workspace root")
				}
				// Both servers commit their own edits. On row-locking databases
				// commit the append just before the delete reads the row orders.
				if !inserted && strings.Contains(q, ",collection_order FROM workspace_metadata_records WHERE workspace_key=?") {
					appendRows()
				}
			})
			tx, err := writer.db.BeginTx(ctx, writer.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			refs := newIssueReferences(before)
			switch path {
			case "delta":
				_, err = writer.writeWorkspaceMetadataDelta(ctx, tx, ws, before, &empty)
			case "bounded":
				_, err = writer.writeLegacyMetadataSlowFields(ctx, tx, ws, before, empty, names, refs)
			case "streamed":
				_, err = writer.writeStreamedMetadataSlowFields(ctx, tx, ws, before, empty, names, refs, int64(len(root)))
			}
			if err != nil {
				t.Fatal(err)
			}
			if !inserted || path == "delta" && rootReads != 1 {
				t.Fatalf("peer committed=%t, root reads=%d", inserted, rootReads)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if dumpWorkspaceMetadata(t, writer, ws).root != root {
				t.Error("root bytes changed")
			}
			if err := writer.ReloadWorkspace(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			loaded := reflect.ValueOf(scaleColdTeamNative(t, writer, ws))
			for _, field := range fields {
				t.Run(field.name, func(t *testing.T) {
					items := loaded.Field(field.index)
					if items.Len() != 1 || items.Index(0).FieldByName("ID").String() != "second" {
						t.Error("reload must return just the peer row")
					}
					for id, removed := range map[string]bool{"first": true, "second": false} {
						version, deleted, err := writer.RecordVersion(t.Context(), ws, RecordKey{field.name, id})
						if err != nil || version == "" || deleted != removed {
							t.Errorf("journal for %s: version=%q deleted=%t err=%v", id, version, deleted, err)
						}
					}
				})
			}
		})
	}
}

func TestMetadataEmptyListPeerDeletion(t *testing.T) {
	for _, path := range []string{"delta", "bounded", "streamed"} {
		t.Run(path, func(t *testing.T) {
			writer, peer, ws := peerScaleStores(t)
			before := storedState(t, writer, ws)
			before.Releases = []domain.Release{{ID: "first"}}
			writeFullMetadata(t, writer, ws, before)
			root := dumpWorkspaceMetadata(t, writer, ws).root
			stamp, err := readMetadataStamp(t.Context(), writer.db, ws)
			if err != nil {
				t.Fatal(err)
			}
			empty := before
			empty.Releases = nil
			writeFullMetadata(t, peer, ws, empty)
			version, deleted, err := writer.RecordVersion(t.Context(), ws, RecordKey{"releases", "first"})
			if err != nil || version == "" || !deleted {
				t.Fatalf("peer deletion: version=%q deleted=%t err=%v", version, deleted, err)
			}
			for name, releases := range map[string][]domain.Release{"nil": nil, "empty": {}} {
				empty.Releases = releases
				t.Run(name, func(t *testing.T) {
					ctx := context.WithValue(t.Context(), inlinePreimageKey{}, stamp)
					tx, err := writer.db.BeginTx(ctx, writer.recordTxOptions())
					if err != nil {
						t.Fatal(err)
					}
					defer tx.Rollback()
					names, refs := []string{"releases"}, newIssueReferences(before)
					switch path {
					case "delta":
						_, err = writer.writeWorkspaceMetadataDelta(ctx, tx, ws, before, &empty)
					case "bounded":
						_, err = writer.writeLegacyMetadataSlowFields(ctx, tx, ws, before, empty, names, refs)
					case "streamed":
						_, err = writer.writeStreamedMetadataSlowFields(ctx, tx, ws, before, empty, names, refs, int64(len(root)))
					}
					var conflict *metadataConflictError
					if !errors.As(err, &conflict) || len(conflict.keys) != 1 || conflict.keys[0] != (metadataRecordKey{"releases", "first"}) {
						t.Fatalf("expected conflict on the deleted release, got %#v", err)
					}
				})
			}
		})
	}
}

func TestMetadataEmptyListsFullWrite(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	before, empty, _, fields := metadataListImages(f.data)
	// A missing optional field and an older inline list still load normally.
	legacy := empty
	legacy.LoopVersions = []domain.LoopVersion{{ID: "same"}, {ID: "same"}}
	writeFullMetadata(t, f.SQLiteStore, ws, legacy)
	shapes := rolloutCollectionShapes(t, f.SQLiteStore, ws)
	if shapes["passkeys"] != "" || shapes["loopVersions"] != "" || len(storedState(t, f.SQLiteStore, ws).LoopVersions) != 2 {
		t.Fatal("unexpected layout for missing or inline lists")
	}
	writeFullMetadata(t, f.SQLiteStore, ws, before)
	root := dumpWorkspaceMetadata(t, f.SQLiteStore, ws).root
	writeFullMetadata(t, f.SQLiteStore, ws, empty)
	got := dumpWorkspaceMetadata(t, f.SQLiteStore, ws)
	if got.root != root {
		t.Error("clearing lists changed the root")
	}
	raw, err := f.expandWorkspaceMetadata(t.Context(), ws, []byte(got.root))
	if err != nil {
		t.Fatal(err)
	}
	var expanded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &expanded); err != nil {
		t.Fatal(err)
	}
	for _, field := range fields {
		if string(expanded[field.name]) != "[]" {
			t.Errorf("expected empty array for %s", field.name)
		}
	}
}

func TestMetadataEmptyListsOtherWriters(t *testing.T) {
	f, view, before := legacyDeltaBudgetFixture(t)
	ws := before.Workspace.URLKey
	before.TeamMembers = []domain.TeamMember{}
	before.WorkflowRuns = []domain.WorkflowRun{{ID: "first"}}
	empty := before
	empty.WorkflowRuns = nil
	changes, root, err := scaleRecordChanges(t.Context(), nil, before, empty)
	if err != nil || len(changes) != 1 || !changes[0].drop || len(root) != 0 {
		t.Errorf("scoped deletion: %d rows, %d root fields, %v", len(changes), len(root), err)
	}

	tx, ctx := legacyDeltaBudgetBegin(t, f, before)
	defer tx.Rollback()
	initial := metadataImage(t, tx, ws)
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if _, writesRoot := isLegacyMetadataWriteStatement(q); writesRoot {
			t.Error("unexpected root update")
		}
	})
	// A scoped append may supply [] for an already row-backed field.
	if err := scaleWriteRoot(ctx, tx, ws, map[string]json.RawMessage{"workflowRuns": json.RawMessage("[]")}); err != nil {
		t.Fatal(err)
	}
	if err := writeRootCollectionArray(ctx, tx, ws, "teamMembers", json.RawMessage("null")); err != nil {
		t.Fatal(err)
	}
	ctx = context.WithValue(ctx, workflowRunStreamKey{}, true)
	ctx = context.WithValue(ctx, legacyMetadataExtraFieldsKey{}, []string{"workflowRuns"})
	image, err := view.persistLegacyMetadataImage(ctx, tx, ws, legacyCountWriteCapture(t, before), legacyCountWriteCapture(t, empty))
	if err != nil {
		t.Fatal(err)
	}
	defer image.Release()
	got := metadataImage(t, tx, ws)
	if got.Root != initial.Root || len(got.Rows) != len(initial.Rows)-1 {
		t.Error("expected just the workflow row deletion")
	}
}
