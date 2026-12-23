package main

import (
	"encoding/json"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestInitiativeUpdateToolStoredScope(t *testing.T) {
	f := newCommentToolFixture(t)
	f.limit(t, false)
	// Finish installing the keys before /mcp records the first key use
	// asynchronously in the same workspace.
	installation := f
	installation.appKey.Scopes = append(installation.appKey.Scopes, "initiative:read")
	installation.addApplication(t, f.data.Teams[0].ID)
	limited := f
	limited.appKey.ID = idgen.New("key_")
	limited.appKey.SecretHash = secretHash(idgen.New("test_"))
	limited.appKey.Scopes = []string{"read", "write", "initiative:read"}
	f.change(t, func(data *domain.Bootstrap) { data.APIKeys = append(data.APIKeys, limited.appKey) })
	args := map[string]any{"type": "initiative", "initiative": f.initiative, "body": "Posted by app"}
	answered, refused := f.tool(t, "app", "save_status_update", args)
	var update struct{ ID string }
	if refused != "" || json.Unmarshal([]byte(answered), &update) != nil || update.ID == "" {
		t.Fatalf("post: %s", refused)
	}
	if err := limited.toolFor(t, "author", "save_status_update", map[string]any{"type": "project", "project": f.project, "body": "Project"}); err != nil {
		t.Fatalf("project: %v", err)
	}
	for _, id := range []string{"", update.ID} {
		args["id"] = id
		args["body"] = idgen.New("refused_")
		if err := limited.toolFor(t, "author", "save_status_update", args); err == nil || f.marked(t)(args["body"].(string)) != 0 {
			t.Errorf("initiative %q: expected scope refusal", id)
		}
		args["body"] = idgen.New("allowed_")
		if err := f.toolFor(t, "author", "save_status_update", args); err != nil {
			t.Errorf("initiative %q: %v", id, err)
		}
	}
}
