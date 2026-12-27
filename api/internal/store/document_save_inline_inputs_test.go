package store

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestDocumentSaveInlineInputs(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	view := coldIncrementalReloadedView(t, f, ws)
	ctx := t.Context()
	const ref = "ci-doc-0"
	var raw []byte
	if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", ws).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	var shapes map[string]string
	if err := json.Unmarshal(root[metadataCollectionsKey], &shapes); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"users", "subscriptions", "notificationPreferences", "pushSubscriptions"} {
		delete(shapes, field)
		if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=?", ws, field); err != nil {
			t.Fatal(err)
		}
	}
	root["users"] = json.RawMessage(`[{"id":"recipient","name":"Reader"}]`)
	root["subscriptions"] = json.RawMessage(`[
		{"id":"other","userId":"neighbor","resourceType":"document","resourceId":"ci-doc-1"},
		{"id":"sub","userId":"recipient","resourceType":"document","resourceId":"ci-doc-0"}
	]`)
	root["notificationPreferences"] = json.RawMessage(`{"recipient":{"userId":"recipient","inbox":{"enabled":false}}}`)
	root["pushSubscriptions"] = json.RawMessage(`[{"id":"push","userId":"recipient","enabled":true}]`)
	for _, field := range []string{"recipients", "large", "projects", "documents"} {
		t.Run(field, func(t *testing.T) {
			if field == "projects" || field == "documents" {
				old, shape := root[field], shapes[field]
				defer func() { root[field], shapes[field] = old, shape }()
				delete(shapes, field)
				root[field] = json.RawMessage(`[{"id":"inline"}]`)
			}
			if field == "large" {
				old := root["subscriptions"]
				defer func() { root["subscriptions"] = old }()
				other := `{"id":"repeat","resourceType":"document","resourceId":"other"},`
				root["subscriptions"] = json.RawMessage("[" + strings.Repeat(other, MetadataRecordPageMaxBytes/len(other)+1) + string(old[1:]))
			}
			root[metadataCollectionsKey], _ = json.Marshal(shapes)
			body, err := json.Marshal(root)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.db.ExecContext(ctx, "UPDATE workspace_states SET data=? WHERE workspace_key=?", body, ws); err != nil {
				t.Fatal(err)
			}
			tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			owner := &ResourceRead{store: view}
			defer owner.Close()
			e := residentDocumentEdit{store: view, workspace: ws, owner: owner, eventType: "document.updated", profile: &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref}}, base: &documentPointBase{best: -1}, saveFence: &documentSaveFence{versions: map[RecordKey]int64{}}}
			// Only oversized roots stream subscriptions. Check them before
			// readSaveRecipients filters the combined inline and SQL inputs.
			streamed := 0
			readCtx := WithSQLStatementObserver(ctx, func(q string) {
				if strings.Contains(q, "field='subscriptions'") {
					streamed = len(e.base.data.Subscriptions)
				}
			})
			err = e.readSaveSnapshot(readCtx, tx)
			if field == "projects" || field == "documents" {
				if !errors.Is(err, ErrMetadataFieldInline) {
					t.Fatalf("shape change: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if field == "large" && streamed != 1 {
				t.Errorf("streamed %d subscriptions, want one", streamed)
			}
			data := e.base.data
			if subs := e.base.subscriptions; len(subs) != 1 || subs[0].ResourceID != ref || subs[0].UserID != "recipient" {
				t.Errorf("unexpected callback subscriptions for %s: %+v", ref, subs)
			}
			pref, ok := data.NotificationPreferences["recipient"]
			if len(data.Users) != 1 || data.Users[0].Name != "Reader" || len(data.Subscriptions) != 1 || data.Subscriptions[0].ResourceID != ref || !ok || pref.Inbox.Enabled || len(data.PushSubscriptions) != 1 || !data.PushSubscriptions[0].Enabled {
				t.Error("save did not read the inline notification inputs")
			}
		})
	}
}
