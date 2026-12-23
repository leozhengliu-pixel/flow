package main

import (
	"encoding/json"
	"testing"
	"time"

	"flow/api/internal/idgen"
)

func TestPersonalToolWrites(t *testing.T) {
	f := newCommentToolFixture(t)
	f.limit(t, false)
	create := func(caller, tool string, args map[string]any) string {
		t.Helper()
		answered, refused := f.tool(t, caller, tool, args)
		var result struct{ ID string }
		if refused != "" || json.Unmarshal([]byte(answered), &result) != nil || result.ID == "" {
			t.Fatalf("%s %s: %s", caller, tool, refused)
		}
		return result.ID
	}
	for kind, parent := range map[string]string{"project": f.project, "initiative": f.initiative} {
		args := map[string]any{"type": kind, kind: parent, "body": "Posted by author"}
		args["id"] = create("author", "save_status_update", args)
		for _, person := range []string{"author", "admin", "colleague"} {
			mark := idgen.New("mark_")
			args["body"] = mark
			err := f.toolFor(t, person, "save_status_update", args)
			allowed := person != "colleague"
			if (err == nil) != allowed || (f.marked(t)(mark) == 1) != allowed {
				t.Errorf("%s for %s: %v", kind, person, err)
			}
		}
	}
	draft := map[string]any{"type": "issue", "title": "Personal", "team": f.data.Teams[0].ID}
	id := create("author", "save_draft", draft)
	create("app", "save_draft", map[string]any{"title": "Own", "team": f.data.Teams[0].ID})
	draft["title"] = "Created for author"
	if err := f.toolFor(t, "author", "save_draft", draft); err != nil {
		t.Errorf("create draft: %v", err)
	}
	edit := map[string]any{"id": id, "title": "Revised"}
	if err := f.toolFor(t, "colleague", "save_draft", edit); err == nil {
		t.Error("edited another person's draft")
	}
	if err := f.toolFor(t, "author", "save_draft", edit); err != nil {
		t.Errorf("update draft: %v", err)
	}
	data, ok := f.repository.WorkspaceMetadataFields(f.key, "drafts")
	if !ok {
		t.Fatal("missing drafts")
	}
	owners := map[string]string{}
	for _, d := range data.Drafts {
		owners[d.Title] = d.UserID
	}
	if owners["Created for author"] != f.people["author"].ID || owners["Revised"] != f.people["author"].ID || owners["Own"] != f.app.ID {
		t.Errorf("draft owners %v", owners)
	}
	remind := map[string]any{"document": f.document, "remindAt": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)}
	if err := f.toolFor(t, "admin", "create_reminder", remind); err == nil {
		t.Error("delegated reminder")
	}
	create("admin", "create_reminder", remind)
	create("app", "create_reminder", remind)
}
