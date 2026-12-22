package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// A member's first summary edit can add a directory entry while leaving
// the workspace viewer alone. The commit and its receipt belong to the
// member even when the reader still has the previous policy installed.
func TestBootstrapProjectBarrierMember(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	peers := newScalePeerServers(t)
	writer, reader := peers.stores[0], peers.stores[1]
	f := scaleCreateFixture(t, writer, peers.servers[0], peers.first)
	ws, id, owner := f.data.Workspace.URLKey, f.data.Workspace.ID, f.data.Viewer.ID
	team := f.data.Teams[0].ID
	member, actor := resourceAccessScaleJoin(t, f, "Project editor", idgen.New("editor-")+"@example.test", "member", team)
	project := authRequest[domain.Project](t, f.admin, http.MethodPost, peers.first.URL+"/api/projects",
		map[string]any{"name": "Shared", "teamIds": []string{team}}, ws, http.StatusCreated)
	peers.stopListening(1)
	if err := reader.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	before, err := reader.WorkspacePeerState(t.Context(), ws)
	if err != nil || !before.Current || owner == actor.ID {
		t.Fatalf("expected a current peer and separate principals: %v", err)
	}
	checkDefault := func() {
		t.Helper()
		view, ok, err := writer.BeginInstalledViewerRead(t.Context(), ws)
		if err != nil || !ok {
			t.Fatalf("missing installed viewer: %v", err)
		}
		defer view.Close()
		if view.Viewer().ID != owner {
			t.Fatal("expected the owner as the workspace viewer")
		}
	}
	checkDefault()

	request := func(client *http.Client, method, url, body, token string, result any) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("X-Workspace-Key", ws)
		req.Header.Set(journalBarrierHeader, token)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(result) != nil {
			t.Fatalf("invalid %s response, status=%d", method, resp.StatusCode)
		}
		return resp.Header.Get(journalBarrierHeader)
	}
	var committed atomic.Pointer[domain.RealtimeEvent]
	writer.SetRealtimeSink(func(key string, e domain.RealtimeEvent) {
		if key == ws && e.Type == "project.updated" && e.AggregateID == project.ID {
			committed.Store(&e)
		}
		f.service.publishRealtime(key, e)
	})
	defer writer.SetRealtimeSink(f.service.publishRealtime)
	var edited domain.Project
	token := request(member, http.MethodPatch, peers.first.URL+"/api/projects/"+project.ID, `{"summary":"Member edit"}`, "request", &edited)
	if edited.ID != project.ID || edited.Summary != "Member edit" {
		t.Fatal("missing member edit")
	}
	checkDefault()
	after, err := reader.WorkspacePeerState(t.Context(), ws)
	if err != nil || after.Current || after.Head <= before.Head || after.MetadataRevision <= before.MetadataRevision {
		t.Fatalf("expected the edit to leave the reader behind: %v", err)
	}
	event := committed.Load()
	if event == nil || event.ActorID != actor.ID {
		t.Fatal("missing member event")
	}
	// WorkspacePeerState exposes only the numeric epoch. Use the journal
	// generation and position of this exact event, not a global head.
	proof, err := writer.ReadJournalBarrier(t.Context(), ws, id, actor.ID, event.ID)
	if err != nil {
		t.Fatal(err)
	}
	if token != journalBarrierTag(id, actor.ID, proof.AuthzEpoch)+"."+proof.Head {
		t.Fatal("edit receipt did not identify the member and committed position")
	}
	for _, tc := range []struct {
		client      *http.Client
		viewer, ack string
	}{{member, actor.ID, token}, {f.admin, owner, ""}} {
		var data domain.Bootstrap
		ack := request(tc.client, http.MethodGet, peers.second.URL+"/api/issue-records/bootstrap", "", token, &data)
		if ack != tc.ack || data.Viewer.ID != tc.viewer || data.Workspace.ID != id ||
			!slices.ContainsFunc(data.Projects, func(p domain.Project) bool { return p.ID == project.ID && p.Summary == edited.Summary }) {
			t.Fatalf("wrong receipt, viewer or project on peer, member=%t", tc.client == member)
		}
	}
}
