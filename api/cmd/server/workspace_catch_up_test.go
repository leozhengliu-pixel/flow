package main

import (
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// catchUpPeers is a workspace on two servers. The second one no longer hears
// of the first one's changes.
func catchUpPeers(t *testing.T) (peerServers, scalePlatformFixture) {
	t.Helper()
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	peers := newScalePeerServers(t)
	f := scaleCreateFixture(t, peers.stores[0], peers.servers[0], peers.first)
	if err := peers.servers[1].ensureCurrentWorkspace(t.Context(), f.data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	peers.stopListening(1)
	return peers, f
}

// A request admitted from SQL does not wait for the installed copy. When the
// event about a policy change is lost, such a request must still end the old
// answer of the readers that use the copy without a workspace request.
func TestRequestAdmittedFromSQLEndsOldPolicyAnswer(t *testing.T) {
	peers, f := catchUpPeers(t)
	workspace := f.data.Workspace.URLKey
	token := authRequest[store.SCIMToken](t, f.admin, http.MethodPost, peers.first.URL+"/api/scim/tokens", map[string]any{"name": "directory"}, workspace, http.StatusCreated)
	// The token switched provisioning on.
	if err := peers.stores[1].ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	directory := func() int {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, peers.second.URL+"/scim/v2/"+workspace+"/Users", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+token.Secret)
		response, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		return response.StatusCode
	}
	if status := directory(); status != http.StatusOK {
		t.Fatalf("directory before the change: %d", status)
	}
	if status := authRequestStatus(t, f.admin, http.MethodPatch, peers.first.URL+"/api/workspace/preferences", map[string]any{"scimEnabled": false}, workspace); status != http.StatusOK {
		t.Fatalf("switch provisioning off: %d", status)
	}
	if status := directory(); status != http.StatusOK {
		t.Fatalf("the second server heard of the change without its event: %d", status)
	}
	if status := authRequestStatus(t, f.admin, http.MethodGet, peers.second.URL+"/api/projects", nil, workspace); status != http.StatusOK {
		t.Fatalf("projects: %d", status)
	}
	asked := time.Now()
	for directory() == http.StatusOK {
		if time.Since(asked) > 10*time.Second {
			t.Fatal("the directory still answers after provisioning was switched off")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The copy is refreshed once, and only when the event did not do it in time.
func TestCatchUpRefreshesOnlyWhatTheEventMissed(t *testing.T) {
	peers, f := catchUpPeers(t)
	workspace, second := f.data.Workspace.URLKey, peers.servers[1]
	enabled := false
	// change edits a setting on the first server and returns the revision that
	// a read on the second one then sees.
	change := func() missingRevision {
		t.Helper()
		enabled = !enabled
		if status := authRequestStatus(t, f.admin, http.MethodPatch, peers.first.URL+"/api/workspace/preferences", map[string]any{"scimEnabled": enabled}, workspace); status != http.StatusOK {
			t.Fatalf("change a setting: %d", status)
		}
		read, err := second.store.BeginIssueReadSnapshot(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		revision, behind := read.MissingRevision()
		if !behind {
			t.Fatal("the read did not see that the copy is behind")
		}
		return missingRevision{revision, time.Now()}
	}
	entry := func() *workspaceCatchUp {
		second.workspaceCatchUps.mu.Lock()
		defer second.workspaceCatchUps.mu.Unlock()
		if c := second.workspaceCatchUps.pending[workspace]; c != nil {
			held := *c
			return &held
		}
		return nil
	}
	// check runs the timer's work now and counts the reloads it made.
	check := func(first, highest missingRevision) int64 {
		second.workspaceCatchUps.mu.Lock()
		second.workspaceCatchUps.pending = map[string]*workspaceCatchUp{workspace: {first: first, highest: highest, running: true}}
		second.workspaceCatchUps.mu.Unlock()
		before := workspaceReloadCount()
		second.catchUpWorkspace(workspace)
		return workspaceReloadCount() - before
	}

	arrived := change()
	if err := second.store.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	if reloads := check(arrived, arrived); reloads != 0 || entry() != nil {
		t.Errorf("event in time: %d reloads, entry kept=%t", reloads, entry() != nil)
	}
	missed := change()
	if reloads := check(missed, missed); reloads != 1 || entry() != nil {
		t.Errorf("event missed: %d reloads, entry kept=%t", reloads, entry() != nil)
	}
	// The newer revision gets its own grace.
	newer := change()
	if reloads := check(missed, newer); reloads != 0 {
		t.Errorf("newer revision: %d reloads before its event was due", reloads)
	}
	for asked := time.Now(); entry() != nil; time.Sleep(20 * time.Millisecond) {
		if time.Since(asked) > 10*time.Second {
			t.Fatal("the newer revision was never checked")
		}
	}
	if !second.store.InstalledCopyReached(workspace, newer.WorkspaceRevision) {
		t.Error("the copy did not reach the newer revision")
	}
}

// A refresh that fails is not repeated until a later note, and not at once.
func TestCatchUpWaitsAfterAFailedRefresh(t *testing.T) {
	peers, _ := catchUpPeers(t)
	const missing = "no-such-workspace"
	service := peers.servers[1]
	q := &service.workspaceCatchUps
	service.noteWorkspaceBehind(missing, store.WorkspaceRevision{})
	failed := func() (int, time.Time, bool) {
		q.mu.Lock()
		defer q.mu.Unlock()
		c := q.pending[missing]
		return c.failures, c.notBefore, c.running
	}
	for asked := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if failures, _, running := failed(); failures == 1 && !running {
			break
		}
		if time.Since(asked) > 10*time.Second {
			t.Fatal("the refresh of a missing workspace did not fail")
		}
	}
	for range 50 {
		service.noteWorkspaceBehind(missing, store.WorkspaceRevision{})
	}
	time.Sleep(2 * workspaceCatchUpGrace)
	if failures, notBefore, _ := failed(); failures != 1 && time.Now().Before(notBefore) {
		t.Errorf("%d refreshes while waiting", failures)
	}
}

// goroutinesIn counts the goroutines of this process that are inside function.
func goroutinesIn(function string) int {
	buffer := make([]byte, 16<<20)
	running := 0
	for _, stack := range strings.Split(string(buffer[:runtime.Stack(buffer, true)]), "\n\n") {
		if strings.Contains(stack, function+"(") {
			running++
		}
	}
	return running
}

// A refresh that loses to another image has failed only if that image lacks
// the revision.
func TestCatchUpAfterALostRefresh(t *testing.T) {
	peers, f := catchUpPeers(t)
	workspace, second := f.data.Workspace.URLKey, peers.servers[1]
	q := &second.workspaceCatchUps
	change := func(enabled bool) {
		t.Helper()
		if status := authRequestStatus(t, f.admin, http.MethodPatch, peers.first.URL+"/api/workspace/preferences", map[string]any{"scimEnabled": enabled}, workspace); status != http.StatusOK {
			t.Fatalf("change a setting: %d", status)
		}
	}
	install := func() {
		t.Helper()
		if err := second.store.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
	}
	// lose checks the copy for its missing revision. The refresh it waits for
	// ends with a lost race, after meanwhile. It returns the entry left.
	lose := func(meanwhile func()) *workspaceCatchUp {
		t.Helper()
		read, err := second.store.BeginIssueReadSnapshot(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		revision, behind := read.MissingRevision()
		read.Close()
		if !behind {
			t.Fatal("the read did not see that the copy is behind")
		}
		missing := missingRevision{revision, time.Now()}
		q.mu.Lock()
		q.pending = map[string]*workspaceCatchUp{workspace: {first: missing, highest: missing, running: true}}
		q.mu.Unlock()
		versions := &second.workspaceVersions
		load := &workspaceReload{done: make(chan struct{}), started: time.Now()}
		versions.mu.Lock()
		if versions.loading == nil {
			versions.loading = map[string]*workspaceReload{}
		}
		versions.loading[workspace] = load
		versions.mu.Unlock()
		checked := make(chan struct{})
		go func() {
			defer close(checked)
			second.catchUpWorkspace(workspace)
		}()
		// Only a check that found the copy behind gets as far as the refresh.
		for asked := time.Now(); goroutinesIn("(*server).refreshBehindWorkspace") == 0; time.Sleep(10 * time.Millisecond) {
			if time.Since(asked) > 10*time.Second {
				t.Fatal("the check does not wait for the refresh")
			}
		}
		meanwhile()
		versions.mu.Lock()
		load.err = store.ErrWorkspaceReloadRace
		delete(versions.loading, workspace)
		close(load.done)
		versions.mu.Unlock()
		<-checked
		q.mu.Lock()
		defer q.mu.Unlock()
		if c := q.pending[workspace]; c != nil {
			left := *c
			return &left
		}
		return nil
	}

	change(true)
	if left := lose(install); left != nil {
		t.Errorf("the winner has the revision, but the note stays: %d failures", left.failures)
	}
	change(false)
	if left := lose(func() {}); left == nil || left.failures != 1 || left.running || !left.notBefore.After(time.Now()) {
		t.Errorf("the winner lacks the revision, but no pause follows: %+v", left)
	}
}

// While a writer holds the lock, a request that sees the copy behind answers,
// and its refresh costs no more than the one an event starts: one waits, with
// the same working memory, and nothing is left once it is done.
func TestCatchUpWhileTheWriterIsBusy(t *testing.T) {
	peers, f := catchUpPeers(t)
	workspace, second := f.data.Workspace.URLKey, peers.servers[1]
	change := func(enabled bool) {
		t.Helper()
		if status := authRequestStatus(t, f.admin, http.MethodPatch, peers.first.URL+"/api/workspace/preferences", map[string]any{"scimEnabled": enabled}, workspace); status != http.StatusOK {
			t.Fatalf("change a setting: %d", status)
		}
	}
	eventually := func(what string, reached func() bool) {
		t.Helper()
		for asked := time.Now(); !reached(); time.Sleep(10 * time.Millisecond) {
			if time.Since(asked) > 10*time.Second {
				t.Fatalf("not reached: %s", what)
			}
		}
	}
	// refresh returns the working memory held while the refresh that start
	// causes waits for the lock.
	refresh := func(start, meanwhile func()) int {
		t.Helper()
		if work := second.store.MetadataWorkUsedForTesting(); work != 0 {
			t.Fatalf("%d bytes of working memory before the refresh", work)
		}
		release := second.store.HoldWriteLockForTesting()
		defer release()
		start()
		eventually("a refresh waits for the writer", func() bool { return second.store.WriteLockWaitersForTesting() > 0 })
		meanwhile()
		// Time enough for the last request to start a refresh of its own.
		time.Sleep(2 * workspaceCatchUpGrace)
		waiting, work := second.store.WriteLockWaitersForTesting(), second.store.MetadataWorkUsedForTesting()
		// The store lets one refresh per workspace wait for the write lock.
		// Others queue before that, out of the count of waiters.
		if running := goroutinesIn("(*SQLiteStore).ReloadWorkspace"); waiting != 1 || running != 1 {
			t.Errorf("%d refreshes under way, %d of them wait for the writer", running, waiting)
		}
		release()
		eventually("the copy is current and holds no working memory", func() bool {
			state, err := second.store.WorkspacePeerState(t.Context(), workspace)
			return err == nil && state.Current && second.store.MetadataWorkUsedForTesting() == 0
		})
		return work
	}
	requests := func() {
		t.Helper()
		for range 20 {
			if status := authRequestStatus(t, f.admin, http.MethodGet, peers.second.URL+"/api/projects", nil, workspace); status != http.StatusOK {
				t.Fatalf("a request while the writer is busy: %d", status)
			}
		}
	}

	change(true)
	event := refresh(func() {
		second.receiveRemoteEvent(coordination.EventEnvelope{Workspace: workspace, Event: domain.RealtimeEvent{ID: "event", Type: "workspace_preferences.updated", CreatedAt: time.Now().UTC()}})
	}, func() {})
	// The same change again, this time without an event.
	change(false)
	if err := second.store.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	change(true)
	noted := refresh(requests, requests)
	if event == 0 || noted > event {
		t.Errorf("a waiting refresh holds %d bytes, one started by an event %d", noted, event)
	}
}

// A server can also be behind after its own write: based on a copy that lacks
// another server's change, the write leaves a copy of unknown revision. The
// server counts its own event as seen, so only the note brings the copy back.
func TestCatchUpAfterTheServersOwnWrite(t *testing.T) {
	peers, f := catchUpPeers(t)
	workspace, second := f.data.Workspace.URLKey, peers.servers[1]
	create := func(name string) string {
		t.Helper()
		return authRequest[domain.Project](t, f.admin, http.MethodPost, peers.first.URL+"/api/projects", map[string]any{"name": name, "teamIds": []string{f.data.Teams[0].ID}}, workspace, http.StatusCreated).ID
	}
	theirs, own := create("Theirs"), create("Own")
	if err := second.store.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	edit := func(url, id string, change map[string]string) {
		t.Helper()
		if status := authRequestStatus(t, f.admin, http.MethodPatch, url+"/api/projects/"+id, change, workspace); status != http.StatusOK {
			t.Fatalf("edit a project: %d", status)
		}
	}
	current := func() bool {
		t.Helper()
		state, err := second.store.WorkspacePeerState(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		return state.Current
	}
	// The write's own admission also sees the copy behind. Hold its note back,
	// so that the copy is judged as the write leaves it.
	notes := &second.workspaceCatchUps
	notes.mu.Lock()
	notes.grace = time.Hour
	notes.mu.Unlock()
	edit(peers.first.URL, theirs, map[string]string{"name": "Changed elsewhere"})
	edit(peers.second.URL, own, map[string]string{"summary": "Changed here"})
	version, err := second.sharedWorkspaceVersion(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	second.workspaceVersions.record(workspace, version)
	if current() {
		t.Fatal("the server's own write left a current copy")
	}
	notes.mu.Lock()
	notes.grace, notes.pending = 0, nil
	notes.mu.Unlock()
	if status := authRequestStatus(t, f.admin, http.MethodGet, peers.second.URL+"/api/projects", nil, workspace); status != http.StatusOK {
		t.Fatalf("a request on the copy left behind: %d", status)
	}
	for asked := time.Now(); !current(); time.Sleep(10 * time.Millisecond) {
		if time.Since(asked) > 10*time.Second {
			t.Fatal("the copy stays behind the server's own write")
		}
	}
}
