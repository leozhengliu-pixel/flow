package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestRawLogicalRecoveryTightSpool(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	const records = 96
	fields := []string{"projects", "documents", "aiConversations"}
	body := strings.Repeat("x", 20<<10)
	markup := strings.Repeat("<p>x</p>", (20<<10)/len("<p>x</p>"))
	largeBody := strings.Repeat("y", 300<<10)
	wantBody := func(field string, ordinal int) string {
		if field == "documents" {
			if ordinal == 17 {
				return largeBody
			}
			return markup
		}
		return body
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=?`, workspace); err != nil {
		t.Fatal(err)
	}
	root := fmt.Sprintf(`{"workspace":{"id":%q},"projectDisplayDefault":{"old":true},"_flowCollections":{"projects":"array","documents":"array","aiConversations":"array","projectDisplayDefault":"map"}}`, f.data.Workspace.ID)
	if _, err := tx.ExecContext(ctx, `UPDATE workspace_states SET data=? WHERE workspace_key=?`, []byte(root), workspace); err != nil {
		t.Fatal(err)
	}
	for _, field := range fields {
		for ordinal := range records {
			id := strconv.Itoa(records - ordinal)
			text := wantBody(field, ordinal)
			var value any
			switch field {
			case "projects":
				value = domain.Project{ID: id, Description: text}
			case "documents":
				value = domain.Document{ID: id, Content: text}
			case "aiConversations":
				value = domain.AIConversation{ID: id, Title: text}
			}
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?)`,
				workspace, field, id, ordinal, raw); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'projectDisplayDefault','new',0,?)`,
		workspace, []byte(`false`)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// One set of frames fits, but a second workspace-wide copy of the
	// bodies would exceed the logical disk limit. Compatibility spooling
	// is disabled independently.
	disk, descriptors, spools := metadataLogicalDiskUsed.Load(), metadataLogicalDescriptorsUsed.Load(), recordSpoolBytes.Load()
	t.Setenv("FLOW_METADATA_SOURCE_DISK_BYTES", strconv.FormatInt(disk+(8<<20), 10))
	t.Setenv("FLOW_RECORD_SPOOL_MAX_BYTES", "0")
	view := &SQLiteStore{db: f.db, dialect: f.dialect, maxStateBytes: f.maxStateBytes, metadataResidency: newMetadataResidency()}
	view.metadataResidency.requireCoverage = false
	ctx, release, err := view.admitMetadataWork(ctx, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	tx, err = f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	source, err := view.readRawMetadataLogicalSourceValidated(ctx, tx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil || source.Stamp() != stamp {
		t.Fatal("recovery lost the snapshot stamp", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	release()
	ctx = t.Context()
	for _, field := range fields {
		index, _, _ := metadataLogicalField(field)
		ordinal := 0
		if err := source.fields[index].Children(ctx, func(_ reflect.Value, item metadataLogicalNode) error {
			value, err := item.Value(ctx, int(item.cost))
			if err != nil {
				return err
			}
			var id, text string
			switch row := value.Interface().(type) {
			case domain.Project:
				id, text = row.ID, row.Description
			case domain.Document:
				id, text = row.ID, row.Content
			case domain.AIConversation:
				id, text = row.ID, row.Title
			}
			if id != strconv.Itoa(records-ordinal) || text != wantBody(field, ordinal) {
				return fmt.Errorf("%s record %d has incorrect order or body", field, ordinal)
			}
			ordinal++
			return nil
		}); err != nil || ordinal != records {
			t.Fatalf("%s recovered %d records: %v", field, ordinal, err)
		}
	}
	index, _, _ := metadataLogicalField("projectDisplayDefault")
	value, err := source.fields[index].Value(ctx, 1<<20)
	if err != nil || string(value.Bytes()) != `{"new":false,"old":true}` {
		t.Fatal("raw object merge failed with compatibility spooling disabled", err)
	}
	var installed int64
	for _, storage := range source.stores {
		installed += storage.bytes
	}
	if metadataLogicalDiskUsed.Load() != disk+installed || recordSpoolBytes.Load() != spools || view.WorkspaceMetadataDecodes() != 0 || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("recovery retained scratch space, work, or a full workspace decode")
	}
	source.Release()
	if metadataLogicalDiskUsed.Load() != disk || metadataLogicalDescriptorsUsed.Load() != descriptors {
		t.Fatal("releasing the recovered source leaked quota")
	}
}

func TestRawLogicalRecoveryCanceledPageReleasesScratch(t *testing.T) {
	f, _, _ := warmLogicalFixture(t)
	view := &SQLiteStore{db: f.db, dialect: f.dialect, maxStateBytes: f.maxStateBytes, metadataResidency: newMetadataResidency()}
	tx, err := f.db.BeginTx(t.Context(), metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	disk, descriptors, spools := metadataLogicalDiskUsed.Load(), metadataLogicalDescriptorsUsed.Load(), recordSpoolBytes.Load()
	request, cancel := context.WithCancel(t.Context())
	defer cancel()
	pageStarted := false
	request = WithSQLStatementObserver(request, func(query string) {
		if strings.Contains(query, "AND record_key IN (") {
			pageStarted = true
			cancel()
		}
	})
	ctx, release, err := view.admitMetadataWork(request, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	source, err := view.readRawMetadataLogicalSource(ctx, tx, f.data.Workspace.URLKey)
	release()
	if source != nil {
		source.Release()
		t.Error("canceled recovery returned a source")
	}
	if !pageStarted || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled canonical page started=%t err=%v", pageStarted, err)
	}
	if metadataLogicalDiskUsed.Load() != disk || metadataLogicalDescriptorsUsed.Load() != descriptors ||
		recordSpoolBytes.Load() != spools || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("canceled canonical page leaked recovery resources")
	}
	if _, err := readMetadataStamp(t.Context(), tx, f.data.Workspace.URLKey); err != nil {
		t.Fatal("canceled recovery closed its caller's snapshot", err)
	}
}
