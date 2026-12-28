package main

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestMCPSaveDocumentHistory(t *testing.T) {
	db := newScaleDatabase(t)
	const id = "document-save-history"
	const size = 200 << 10
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.seed", id, nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		doc := domain.Document{ID: id, SlugID: "plan", Title: "Plan", Content: "Current draft", Icon: "book", Color: "blue",
			Creator: data.Viewer, TeamIDs: []string{data.Teams[0].ID}, ProjectIDs: []string{}, CreatedAt: now, UpdatedAt: now, Version: 1}
		for i := range 21 {
			content := doc.Content
			if i != 0 {
				content = strings.Repeat(string(rune('a'+i)), size)
			}
			doc.Revisions = append(doc.Revisions, domain.DocumentRevision{ID: fmt.Sprintf("plan-%d", i), DocumentID: id,
				Title: doc.Title, Content: content, Author: data.Viewer, CreatedAt: now.Add(-time.Duration(i) * time.Hour)})
		}
		data.Documents = append(data.Documents, doc)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	db.reopen(t)
	s := &server{store: db.repo, uploadPath: t.TempDir()}
	newTestHandler(t, s)
	<-s.backgroundWork().stop() // Keep asynchronous deliveries out of the statement comparison.
	actor := mcpActor{WorkspaceKey: db.key, User: db.bootstrap(t).Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	ctx := store.WithColdTool(mcpRouteContext(t.Context(), actor))
	path := "/api/documents/" + pathID(id)
	var baseline map[string]int
	// Run the tool with a cold cache, then the original full PATCH (which
	// warms it), then the tool again. Only the icon changes on each write.
	for _, tc := range []struct {
		icon string
		full bool
	}{{"star", false}, {"flag", true}, {"moon", false}} {
		icon := tc.icon
		data := db.bootstrap(t)
		before, err := documentByID(&data, id)
		if err != nil || len(before.Revisions) != 21 {
			t.Fatalf("expected current and 20 historical revisions: %v", err)
		}
		for _, revision := range before.Revisions[1:] {
			if revision.Offloaded["body"].Key == "" || revision.Content != "" {
				t.Fatalf("revision %s was not offloaded", revision.ID)
			}
		}
		writes := map[string]int{}
		call := store.WithSQLStatementObserver(ctx, func(q string) {
			switch strings.ToUpper(strings.Fields(q)[0]) {
			case "INSERT", "UPDATE", "DELETE", "REPLACE":
				writes[q]++
			}
		})
		call, closeReads := beginMetadataOutputReads(withToolWriteAccess(call, actor, data))
		var responseBytes int
		call = context.WithValue(call, toolResponseSizeKey{}, func(n int) { responseBytes += n })
		start, objects := db.repo.OffloadedContentReads()
		args := map[string]any{"id": id, "icon": icon}
		preimage, _ := agentSnapshotOf(*before, "")
		capture := &agentChangeCapture{entity: "document", action: "updated", args: args, before: &preimage}
		var result any
		if tc.full {
			_, err = s.invokeMCPRoute(call, actor, http.MethodPatch, path, map[string]string{"id": id}, documentInput{Icon: &icon}, s.updateDocument)
		} else {
			result, err = s.saveMCPDocument(context.WithValue(call, agentChangeCaptureKey{}, capture), actor, data, args)
		}
		closeReads()
		if err != nil {
			t.Fatal(err)
		}
		end, remote := db.repo.OffloadedContentReads()
		reads := end - start + remote - objects
		if len(writes) == 0 {
			t.Fatal("missing write statements")
		}
		if baseline == nil {
			baseline = writes
		} else if !reflect.DeepEqual(writes, baseline) {
			t.Errorf("write statements differ for %s: got %v, want %v", icon, writes, baseline)
		}
		t.Logf("icon %s, full history %t: %d bodies, %d internal bytes", icon, tc.full, reads, responseBytes)
		if tc.full {
			if reads != 20 || responseBytes < 20*size {
				t.Errorf("full PATCH read %d bodies and returned %d bytes", reads, responseBytes)
			}
			continue
		}
		if reads != 0 || responseBytes == 0 || responseBytes >= 64<<10 {
			t.Errorf("save %s read %d bodies and returned %d bytes", icon, reads, responseBytes)
		}
		savedData := db.bootstrap(t)
		saved, err := documentByID(&savedData, id)
		if err != nil || saved.Icon != icon || saved.Version != before.Version+1 || !reflect.DeepEqual(saved.Revisions, before.Revisions) {
			t.Fatalf("unexpected stored document after %s: %v", icon, err)
		}
		want := map[string]any{"id": saved.ID, "slugId": saved.SlugID, "title": saved.Title, "projectIds": saved.ProjectIDs,
			"teamIds": saved.TeamIDs, "issueId": saved.IssueID, "archived": saved.ArchivedAt != nil, "updatedAt": saved.UpdatedAt,
			"updatedBy": saved.UpdatedBy, "url": mcpWorkspaceURL(db.key, args, "document", saved.SlugID)}
		if !jsonEqual(result, want) {
			t.Fatalf("receipt = %v, want %v", result, want)
		}
		postimage, _ := agentSnapshotOf(*saved, "")
		expected := *capture
		expected.after = &postimage
		got := finishAgentChange(db.key, capture, mustJSON(t, result))
		card := finishAgentChange(db.key, &expected, mustJSON(t, want))
		if !reflect.DeepEqual(capture.after, &postimage) || !got.Undoable || !reflect.DeepEqual(got, card) {
			t.Fatalf("change = %+v, want %+v", got, card)
		}
	}
}
