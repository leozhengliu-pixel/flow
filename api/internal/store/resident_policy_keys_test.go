package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestResidentPolicyKeys(t *testing.T) {
	testResidentPolicyKeys(t, false)
}

func TestResidentPolicyKeysWorkspaceSettings(t *testing.T) {
	testResidentPolicyKeys(t, true)
}

func testResidentPolicyKeys(t *testing.T, settingsOnly bool) {
	t.Helper()
	f, view, tx := residentBoundsFixture(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", ws).Scan(&raw); err != nil {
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
	fields := []string{"teams", "teamSettings", "workspaceSettings"}
	for _, name := range fields {
		shapes[name] = "map"
		delete(root, name)
		if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=?", ws, name); err != nil {
			t.Fatal(err)
		}
	}
	shapes["teams"] = "array"
	setManifest := func() {
		t.Helper()
		b, err := json.Marshal(shapes)
		if err != nil {
			t.Fatal(err)
		}
		root[metadataCollectionsKey] = b
		b, err = json.Marshal(root)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE workspace_states SET data=? WHERE workspace_key=?", b, ws); err != nil {
			t.Fatal(err)
		}
	}
	setManifest()
	add := func(field string, key any, body string) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,1,?)", ws, field, key, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	add("teamSettings", "same", "{}")
	add("teams", "same", `{"id":"same"}`)
	checks, keys, combined := 0, 0, 0
	observe := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, ">191") {
			checks++
			if strings.Contains(q, "FROM workspace_states WHERE workspace_key=?") {
				combined++
			}
		}
		if strings.Contains(q, "SELECT record_key,") {
			keys++
		}
	})
	if settingsOnly {
		add("workspaceSettings", "requireTwoFactor", "true")
		fields = []string{"workspaceSettings"}
	}
	// The writable fixture starts with per-field checks on network stores.
	want, joint := len(fields), 0
	if f.dialect == "sqlite" {
		want, joint = 1, 1
	}
	var work uint64
	reserve := func(n uint64) error {
		work += n
		return nil
	}
	before, stamp, cost, err := view.readResidentWorkspacePolicy(observe, tx, ws, reserve, true, fields...)
	if err != nil || checks != want || combined != joint || work == 0 {
		t.Fatalf("first policy checks=%d/%d combined=%d/%d work=%d err=%v", checks, want, combined, joint, work, err)
	}
	if settingsOnly {
		if !before.WorkspaceSettings.RequireTwoFactor || len(before.Teams) != 0 {
			t.Fatal("expected only the split workspace settings")
		}
	} else if len(before.Teams) != 1 || before.Teams[0].ID != "same" {
		t.Fatal("missing split team")
	}
	tx.repeatableRead = true
	wantWork := work
	checks, combined, work = 0, 0, 0
	after, next, total, err := view.readResidentWorkspacePolicy(observe, tx, ws, reserve, true, fields...)
	if err != nil || checks != 1 || !reflect.DeepEqual(before, after) || stamp != next || cost != total || work != wantWork {
		t.Fatalf("fixed policy checks=%d cost=%d/%d work=%d/%d err=%v", checks, total, cost, work, wantWork, err)
	}
	if combined != 1 {
		t.Fatalf("fixed snapshot combined key checks=%d, want 1", combined)
	}
	if !settingsOnly {
		checks, combined = 0, 0
		if _, _, _, err := view.readResidentWorkspacePolicy(observe, tx, ws, nil, true, fields[:2]...); err != nil || checks != 1 || combined != 0 {
			t.Fatalf("other projection checks=%d combined=%d err=%v", checks, combined, err)
		}
		// A missing field is allowed only if there are no rows for it.
		delete(shapes, "workspaceSettings")
		setManifest()
		empty, _, _, err := view.readResidentWorkspacePolicy(observe, tx, ws, nil, true, fields...)
		if err != nil || !reflect.DeepEqual(empty, after) {
			t.Fatalf("missing empty field changed the result: %v", err)
		}
	}
	delete(shapes, fields[0])
	setManifest()
	keys = 0
	if _, _, _, err := view.readResidentWorkspacePolicy(observe, tx, ws, nil, true, fields...); !errors.Is(err, ErrBoundedMetadataCoverage) || keys != 0 {
		t.Fatalf("unlisted rows reached scan: keys=%d err=%v", keys, err)
	}
	shapes["teams"], shapes["workspaceSettings"] = "array", "map"
	setManifest()
	switch f.dialect {
	case "sqlite":
		if settingsOnly {
			add("workspaceSettings", []byte("requireTwoFactor"), "false")
		} else {
			add("teams", []byte("same"), "{}")
		}
	case "postgres":
		add("workspaceSettings", strings.Repeat("名", 64), "true")
	default:
		return // MySQL bounds key bytes at insertion.
	}
	keys, checks, combined = 0, 0, 0
	_, _, _, err = view.readResidentWorkspacePolicy(observe, tx, ws, nil, true, fields...)
	if !errors.Is(err, ErrMetadataRecordQuery) || keys != 0 || checks != 1 || combined != 1 {
		t.Fatalf("invalid key reached scan: checks=%d combined=%d transfers=%d err=%v", checks, combined, keys, err)
	}
}
