package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func TestIssueBootstrapSessionImage(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	peers := newScalePeerServers(t)
	repo := peers.stores[0]
	f := scaleCreateFixture(t, repo, peers.servers[0], peers.first)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	member, viewer := resourceAccessScaleJoin(t, f, "Bootstrap member", idgen.New("bootstrap-")+"@example.test", "member", team)
	peers.stopListening(0)
	peers.stopListening(1)
	project := authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects",
		map[string]any{"name": "Original", "teamIds": []string{team}}, ws, http.StatusCreated)
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]string{"title": "Original", "teamId": team}, ws, http.StatusCreated)
	if _, err := repo.ReplaceTeamDefaultFavorites(t.Context(), ws, team, []domain.TeamDefaultFavorite{
		{ResourceType: "project", ResourceID: project.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	// Start with no image from setup or an unrelated reader. The session
	// path must populate the cache itself before opening its projection.
	repo.ForgetResidentImageForTesting(ws)
	type sample struct {
		body                          []byte
		served                        string
		statements, epochs            int64
		builds, patches, sharedBuilds int64
		inSnapshot, patchesInSnapshot int64
		recoveries                    int64
	}
	load := func(client *http.Client) sample {
		t.Helper()
		var statements, epochs atomic.Int64
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			statements.Add(1)
			if strings.Contains(q, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs") {
				epochs.Add(1)
			}
		})
		var trace *telemetry.BootstrapImage
		var start, recovery map[string]int64
		var got sample
		ctx = store.WithBootstrapSnapshotObserverForTesting(ctx, func(ctx context.Context, open bool) {
			counts := store.ResidentImageStatsForTesting()
			if open {
				if start != nil {
					t.Error("previous SQL snapshot did not close")
				}
				recovery = store.SnapshotRecoveryStatsForTesting()
				trace = telemetry.BootstrapImageFrom(ctx)
				start = counts
				return
			}
			if counts["refusals"] != start["refusals"] {
				t.Error("image build refused inside SQL snapshot")
			}
			after := store.SnapshotRecoveryStatsForTesting()
			got.recoveries += after["derived"] - recovery["derived"] + after["fullReads"] - recovery["fullReads"]
			got.inSnapshot += counts["builds"] - start["builds"]
			got.patchesInSnapshot += counts["incrementalBuilds"] - start["incrementalBuilds"]
			start = nil
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/issue-records/bootstrap", nil)
		req.Header.Set("X-Workspace-Key", ws)
		for _, cookie := range client.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		before := store.ResidentImageStatsForTesting()
		f.host.Config.Handler.ServeHTTP(w, req)
		after := store.ResidentImageStatsForTesting()
		if w.Code != http.StatusOK || start != nil || trace == nil || statements.Load() == 0 {
			t.Fatalf("session bootstrap status=%d snapshot=%t statements=%d", w.Code, trace != nil, statements.Load())
		}
		got.body, got.served, got.statements = w.Body.Bytes(), trace.Sample().Served, statements.Load()
		got.epochs = epochs.Load()
		got.builds = after["builds"] - before["builds"]
		got.patches = after["incrementalBuilds"] - before["incrementalBuilds"]
		got.sharedBuilds = after["sharedBuilds"] - before["sharedBuilds"]
		return got
	}
	withBudget := func(client *http.Client, budget string) sample {
		t.Helper()
		defer t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", os.Getenv("FLOW_COLD_DECODE_CACHE_BYTES"))
		t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", budget)
		return load(client)
	}
	check := func(label string, client *http.Client, user, name string, favorite bool, maxBuilds int64) sample {
		t.Helper()
		got := load(client)
		// Compare with the same session, snapshot inputs and live checks on
		// the bounded path. Leave the warm image in place for the next load.
		control := withBudget(client, "0")
		t.Logf("%s: builds=%d (patches=%d) in snapshot=%d (patches=%d) served=%s SQL=%d bounded SQL=%d live epochs=%d",
			label, got.builds, got.patches, got.inSnapshot, got.patchesInSnapshot, got.served, got.statements, control.statements, got.epochs)
		if got.served != "resident" || got.builds > maxBuilds || got.inSnapshot != got.patchesInSnapshot || got.patchesInSnapshot > 1 {
			t.Errorf("%s: want resident, at most %d builds and no shared build in the transaction", label, maxBuilds)
		}
		if control.served != "bounded" || got.statements > control.statements || got.epochs != control.epochs || !bytes.Equal(got.body, control.body) {
			t.Errorf("%s: expected bounded response bytes and no additional statements (control=%s)", label, control.served)
		}
		var data domain.Bootstrap
		if err := json.Unmarshal(got.body, &data); err != nil {
			t.Fatal(err)
		}
		if data.Viewer.ID != user || !slices.ContainsFunc(data.Projects, func(p domain.Project) bool { return p.ID == project.ID && p.Name == name }) {
			t.Errorf("%s: wrong viewer or project generation", label)
		}
		if slices.ContainsFunc(data.Favorites, func(item domain.Favorite) bool { return item.ResourceID == project.ID }) != favorite {
			t.Errorf("%s: wrong personal favorite", label)
		}
		return got
	}
	oversize := withBudget(member, "4096")
	cold := check("cold", member, viewer.ID, project.Name, true, 1)
	if cold.builds != 1 || cold.inSnapshot != 0 || oversize.served != "bounded" || oversize.inSnapshot != 0 || !bytes.Equal(cold.body, oversize.body) {
		t.Error("expected one cold build before SQL and identical output on budget refusal")
	}
	for range 2 {
		check("repeat", member, viewer.ID, project.Name, true, 0)
	}
	authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+"/api/issue-records/"+issue.Identifier,
		map[string]string{"title": "Edited issue"}, ws, http.StatusOK)
	check("issue", member, viewer.ID, project.Name, true, 0)
	check("issue repeat", member, viewer.ID, project.Name, true, 0)
	rename := func(base, name string) {
		t.Helper()
		authRequest[domain.Project](t, f.admin, http.MethodPatch, base+"/api/projects/"+project.ID,
			map[string]string{"name": name}, ws, http.StatusOK)
	}
	rename(f.host.URL, "Local")
	check("project", member, viewer.ID, "Local", true, 1)
	check("project repeat", member, viewer.ID, "Local", true, 0)
	if err := repo.SetTeamDefaultFavoriteOverride(t.Context(), ws, viewer.ID, "project", project.ID, true); err != nil {
		t.Fatal(err)
	}
	check("override", member, viewer.ID, "Local", false, 0)
	check("other viewer", f.admin, f.data.Viewer.ID, "Local", true, 0)
	check("override repeat", member, viewer.ID, "Local", false, 0)

	if err := peers.stores[1].ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	rename(peers.second.URL, "Peer")
	release := repo.HoldWriteLockForTesting()
	defer release()
	busy := func() sample {
		unlock, err := repo.HoldResidentImageBuildForTesting(t.Context(), ws)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		return load(member)
	}()
	peer := check("peer", member, viewer.ID, "Peer", false, 1)
	// A request-local patch counts as an incremental build. It cannot fill
	// the shared slot, so the first request after release must patch again.
	if busy.served != "resident" || busy.sharedBuilds != 0 || busy.builds != 1 || busy.patches != 1 || busy.inSnapshot != 1 || busy.patchesInSnapshot != 1 {
		t.Errorf("occupied slot: served=%s shared=%d builds=%d patches=%d in snapshot=%d patches in snapshot=%d",
			busy.served, busy.sharedBuilds, busy.builds, busy.patches, busy.inSnapshot, busy.patchesInSnapshot)
	}
	if !bytes.Equal(busy.body, peer.body) || peer.builds != 1 || peer.patches != 1 {
		t.Errorf("expected identical bytes and one shared patch after release, got %d builds and %d patches", peer.builds, peer.patches)
	}
	if repeat := check("peer repeat", member, viewer.ID, "Peer", false, 0); repeat.recoveries != 0 {
		t.Errorf("warm session ran %d snapshot recoveries", repeat.recoveries)
	}
	if state, err := repo.WorkspacePeerState(t.Context(), ws); err != nil || state.Current {
		t.Fatalf("expected peer edit to remain uninstalled: %v", err)
	}
}
