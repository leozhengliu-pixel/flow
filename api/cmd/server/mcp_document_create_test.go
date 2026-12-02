package main

import (
	"strings"
	"testing"
)

// MCP document creation goes straight to the API server: no browser-side
// workspace confirmation can hold it. Each save_document call without an id
// creates exactly one document that the workspace and get_document then see.
func TestMCPSaveDocumentCreatesDocuments(t *testing.T) {
	f := newMCPContractFixture(t)
	before := len(f.repository.Bootstrap().Documents)
	team := f.data.Teams[0]

	cases := []map[string]any{
		{"title": "Launch notes"},
		{"title": "Team plan", "team": team.Key, "content": "## Goals\n\n- Ship it"},
		{"title": "Launch notes"},
	}
	ids := map[string]bool{}
	for _, args := range cases {
		created := mcpObject(t, f, "save_document", args)
		id, _ := created["id"].(string)
		url, _ := created["url"].(string)
		if id == "" || !strings.Contains(url, "/document/") || created["title"] != args["title"] {
			t.Fatalf("create receipt for %v: %v", args, created)
		}
		if ids[id] {
			t.Fatalf("save_document reused document %s for %v", id, args)
		}
		ids[id] = true
		document, ok := f.document(t, id)
		if !ok || document.Title != args["title"] {
			t.Fatalf("created document not stored: %+v %v", document, ok)
		}
		if args["team"] != nil && !strings.Contains(strings.Join(document.TeamIDs, ","), team.ID) {
			t.Fatalf("document team: %+v", document.TeamIDs)
		}
		if content, _ := args["content"].(string); content != "" && !strings.Contains(document.Content, "Ship it") {
			t.Fatalf("document content: %q", document.Content)
		}
		fetched := mcpObject(t, f, "get_document", map[string]any{"id": id})
		if fetched["id"] != id {
			t.Fatalf("get_document after create: %v", fetched)
		}
	}
	if after := len(f.repository.Bootstrap().Documents); after != before+len(cases) {
		t.Fatalf("documents: before %d after %d, want +%d", before, after, len(cases))
	}
}
