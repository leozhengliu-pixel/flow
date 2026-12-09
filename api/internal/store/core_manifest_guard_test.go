package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestCoreManifestGuardCanonicalRows(t *testing.T) {
	for _, field := range []string{"workspace", "viewer", "viewerRole"} {
		for _, hasRow := range []bool{false, true} {
			t.Run(field+map[bool]string{false: "-empty", true: "-row"}[hasRow], func(t *testing.T) {
				f, view, tx := residentScannerFixture(t)
				workspace := f.data.Workspace.URLKey
				var raw []byte
				if err := tx.QueryRowContext(t.Context(), `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var root map[string]json.RawMessage
				var shapes map[string]string
				if err := json.Unmarshal(raw, &root); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(root[metadataCollectionsKey], &shapes); err != nil {
					t.Fatal(err)
				}
				shapes[field] = "map"
				root[metadataCollectionsKey], _ = json.Marshal(shapes)
				raw, _ = json.Marshal(root)
				if _, err := tx.ExecContext(t.Context(), `UPDATE workspace_states SET data=? WHERE workspace_key=?`, raw, workspace); err != nil {
					t.Fatal(err)
				}
				if hasRow {
					if _, err := tx.ExecContext(t.Context(), `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,'name',999,?)`, workspace, field, []byte(`"split-core-value"`)); err != nil {
						t.Fatal(err)
					}
				}
				// The historical reader still understands split core records.
				migration := &SQLiteStore{db: f.db, dialect: f.dialect}
				want, legacyErr := migration.decodeWorkspaceMetadata(t.Context(), workspace, raw, tx)
				if field != "viewerRole" || !hasRow {
					if legacyErr != nil {
						t.Fatal("legacy decoder rejected core fixture", legacyErr)
					}
				}
				if hasRow && field == "workspace" && want.Workspace.Name != "split-core-value" {
					t.Fatal("actual decoder workspace witness did not consume canonical row")
				}
				if hasRow && field == "viewer" && want.Viewer.Name != "split-core-value" {
					t.Fatal("actual decoder viewer witness did not consume canonical row")
				}
				// Root validation alone rejects this layout before a policy
				// scanner or any canonical body transfer can begin.
				if _, _, err := residentMetadataRoot(raw); !errors.Is(err, ErrBoundedMetadataCoverage) {
					t.Fatal("unsupported root core manifest was not rejected", err)
				}
				got, _, _, err := view.readResidentWorkspace(t.Context(), tx, workspace)
				if !errors.Is(err, ErrBoundedMetadataCoverage) || !reflect.DeepEqual(got, domain.Bootstrap{}) {
					t.Fatal("unsupported canonical core produced a partial result", err)
				}
				if len(view.metadataResidency.cache) != 0 || view.WorkspaceMetadataDecodes() != 0 ||
					view.metadataResidency.work.used != 0 {
					t.Fatal("unsupported core layout fetched/cached a body, decoded all metadata or leaked work")
				}
			})
		}
	}
}

func TestCoreManifestGuardInlineParity(t *testing.T) {
	f, view, tx := residentScannerFixture(t)
	workspace := f.data.Workspace.URLKey
	var raw []byte
	if err := tx.QueryRowContext(t.Context(), `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	core := f.data.Workspace
	core.Name, core.Icon, core.LogoURL = " inline\x00workspace ", "\u5171\u4eab", "https://example.test/logo?x=\u212a"
	when := time.Date(2026, 11, 13, 1, 2, 3, 4, time.UTC)
	core.DeletionRequestedAt = &when
	viewer := f.data.Viewer
	viewer.Name = " inline\x00viewer "
	role := "guest\x00role"
	writeRoot := func() error {
		root["workspace"], _ = json.Marshal(core)
		root["viewer"], _ = json.Marshal(viewer)
		root["viewerRole"], _ = json.Marshal(role)
		encoded, err := json.Marshal(root)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(t.Context(), `UPDATE workspace_states SET data=? WHERE workspace_key=?`, encoded, workspace)
		return err
	}
	if f.dialect == "postgres" {
		// The workspace-state trigger extracts identity from JSONB, which
		// PostgreSQL cannot construct from JSON containing NUL.
		if _, err := tx.ExecContext(t.Context(), `SAVEPOINT inline_core_nul`); err != nil {
			t.Fatal(err)
		}
		var sqlState interface{ SQLState() string }
		if err := writeRoot(); !errors.As(err, &sqlState) || sqlState.SQLState() != "22P05" {
			t.Fatalf("PostgreSQL journal accepted an inline NUL or returned the wrong error: %v", err)
		}
		if _, err := tx.ExecContext(t.Context(), `ROLLBACK TO SAVEPOINT inline_core_nul`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(t.Context(), `RELEASE SAVEPOINT inline_core_nul`); err != nil {
			t.Fatal(err)
		}
		core.Name, viewer.Name, role = " inlineworkspace ", " inlineviewer ", "guestrole"
	}
	if err := writeRoot(); err != nil {
		t.Fatal(err)
	}
	for pass := range 2 {
		got, _, _, err := view.readResidentWorkspace(t.Context(), tx, workspace)
		if err != nil || !reflect.DeepEqual(got.Workspace, core) ||
			!reflect.DeepEqual(got.Viewer, viewer) || got.ViewerRole != role {
			t.Fatalf("ordinary inline core changed pass=%d error=%v", pass, err)
		}
	}
	if view.WorkspaceMetadataDecodes() != 0 || view.metadataResidency.work.used != 0 {
		t.Fatal("inline core triggered complete decode or leaked work")
	}
}

func TestCoreManifestGuardOtherCollections(t *testing.T) {
	for _, shape := range []string{"array", "map", "updates"} {
		root := map[string]any{
			"workspace": map[string]any{"id": "inline-workspace"},
			metadataCollectionsKey: map[string]string{
				"teams": "array", "teamSettings": "map", "workspaceSettings": "map",
				"documents": shape, "projects": "array",
			},
		}
		raw, _ := json.Marshal(root)
		if _, _, err := residentMetadataRoot(raw); err != nil {
			t.Fatal("core guard changed non-core collection validation", shape, err)
		}
	}
}
