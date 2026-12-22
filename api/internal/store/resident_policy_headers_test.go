package store

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestResidentPolicyHeaders(t *testing.T) {
	f, view, tx := residentBoundsFixture(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	fields := []string{"teams", "teamSettings", "workspaceSettings"}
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
	for _, field := range fields {
		delete(root, field)
		shapes[field] = "map"
	}
	shapes["teams"] = "array"
	manifest, err := json.Marshal(shapes)
	if err != nil {
		t.Fatal(err)
	}
	root[metadataCollectionsKey] = manifest
	raw, err = json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_states SET data=? WHERE workspace_key=?", raw, ws); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name        string
		rows, extra int
		large       bool
	}{
		{"empty", 0, 0, false},
		{"short", 31, 0, false},
		{"full", 32, 3, false},
		{"next", 33, 3, false},
		{"bytes", 3, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx.repeatableRead = false
			for _, field := range fields {
				if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=?", ws, field); err != nil {
					t.Fatal(err)
				}
			}
			add := func(field, key string, order int, body string) {
				t.Helper()
				if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?)", ws, field, key, order, []byte(body)); err != nil {
					t.Fatal(err)
				}
			}
			name := "team"
			if tc.large {
				name = strings.Repeat("x", MetadataRecordPageMaxBytes/2)
			}
			for i := range tc.rows {
				key := fmt.Sprintf("组-%03d", i)
				add("teams", key, -i, fmt.Sprintf(`{"id":%q,"name":%q}`, key, name))
				add("teamSettings", key, i, fmt.Sprintf(`{"teamId":%q}`, key))
				// All aliases update one property. Row zero has the greatest
				// byte key but sorts first by ordinal. Row one must win.
				alias := []byte("welcomemessage")
				for bit := range 6 {
					if i&(1<<bit) != 0 {
						alias[5-bit] -= 'a' - 'A'
					}
				}
				order := 0
				if i == 0 {
					order = -1
				}
				add("workspaceSettings", string(alias), order, fmt.Sprintf(`"alias-%d"`, i))
			}

			// No writes from here through both reads. A different argument
			// order selects the same sorted fields via the original scanner.
			tx.repeatableRead = true
			view.metadataResidency = newMetadataResidency()
			var headers, unions int
			observe := WithSQLStatementObserver(ctx, func(q string) {
				if strings.Contains(q, "SELECT record_key,collection_order,") && !strings.Contains(q, "THEN data ELSE NULL") {
					headers++
					if strings.Contains(q, "UNION ALL") {
						unions++
						if !strings.HasPrefix(q, "SELECT ") {
							t.Error("combined read cannot receive the MySQL cancellation tag")
						}
					}
				}
			})
			var work uint64
			reserve := func(n uint64) error {
				work += n
				return nil
			}
			before, stamp, cost, err := view.readResidentWorkspacePolicy(observe, tx, ws, reserve, true, "teamSettings", "teams", "workspaceSettings")
			if err != nil || headers != 3+tc.extra || unions != 0 || len(before.Teams) != tc.rows || len(before.TeamSettings) != tc.rows {
				t.Fatalf("original headers=%d unions=%d teams=%d settings=%d err=%v", headers, unions, len(before.Teams), len(before.TeamSettings), err)
			}
			if tc.rows > 0 && before.WorkspaceSettings.WelcomeMessage != "alias-1" {
				t.Fatalf("unexpected alias winner %q", before.WorkspaceSettings.WelcomeMessage)
			}
			wantWork := work
			wantHeaders, wantUnions := 3+tc.extra, 0
			if f.dialect == "mysql" || f.dialect == "postgres" {
				wantHeaders, wantUnions = 1+tc.extra, 1
			}
			view.metadataResidency = newMetadataResidency()
			for pass := range 2 {
				headers, unions, work = 0, 0, 0
				after, next, total, err := view.readResidentWorkspacePolicy(observe, tx, ws, reserve, true, fields...)
				if err != nil || !reflect.DeepEqual(before, after) || stamp != next || cost != total || work != wantWork {
					t.Fatalf("pass=%d stamp=%t cost=%d/%d work=%d/%d err=%v", pass, stamp == next, total, cost, work, wantWork, err)
				}
				if headers != wantHeaders || unions != wantUnions {
					t.Fatalf("pass=%d headers=%d want=%d unions=%d want=%d", pass, headers, wantHeaders, unions, wantUnions)
				}
			}
		})
	}
}
