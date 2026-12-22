//go:build loadtest

package main

import (
	"context"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Drive exactly one transition in each direction through the real API
// handlers without opening a network socket or starting a load run.
func TestLoadRigProbeTransitions(t *testing.T) {
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "transitions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	data := repo.Bootstrap()
	session, token, err := repo.Login(t.Context(), "admin@example.test", "test-password")
	if err != nil {
		t.Fatal("fixture login")
	}
	keys := []string{"127.0.0.1:8111", "127.0.0.1:8112"}
	bases := []string{"http://" + keys[0], "http://" + keys[1]}
	s := &server{store: repo}
	handler := newTestHandler(t, s)
	transport := loadRigSnapshotTransport{keys[0]: handler, keys[1]: handler}
	admin := loadRigIdentity{ID: session.User.ID, Token: token, Role: "admin"}
	fixture := loadRigFixture{Workspace: loadRigWorkspace, WorkspaceID: data.Workspace.ID, Admin: admin, Teams: []loadRigTeam{{ID: data.Teams[0].ID}}}
	d := &loadRigDriver{fixture: fixture, bases: bases, admin: loadRigClient(admin, bases, transport, 0), stats: map[string]*loadRigOpStats{}}
	var other domain.Team
	if code, err := loadRigCall(t.Context(), d.admin, http.MethodPost, bases[0]+"/api/workspaces/"+loadRigWorkspace+"/teams", loadRigWorkspace, map[string]string{"name": "Second team", "key": "SND"}, &other); err != nil {
		t.Fatalf("create public team: %d", code)
	}
	people, err := repo.SeedScalePrincipals(t.Context(), loadRigWorkspace, []string{data.Teams[0].ID, other.ID}, 4, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range people {
		d.fixture.Identities = append(d.fixture.Identities, loadRigIdentity{ID: p.User.ID, Token: p.Token, Role: p.Role, TeamIDs: p.TeamIDs})
	}
	p := loadRigPrepareProbes(t, d, []string{"http://127.0.0.1:9111", "http://127.0.0.1:9112"}, 50)
	for _, id := range d.fixture.Identities {
		if id.ID == p.member.ID || id.Token == p.member.Token {
			t.Fatal("probe credential shared with another user")
		}
	}
	if len(d.fixture.Identities) != len(people)-1 {
		t.Fatal("revocation member not reserved")
	}
	old := loadRigReplica.Swap(s)
	t.Cleanup(func() { loadRigReplica.Store(old) })
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, loadRigDeliveryPath, nil)
	r.RemoteAddr = "127.0.0.1:88"
	r.Host = "127.0.0.1:9111"
	r.Header.Set("X-Workspace-Key", loadRigWorkspace)
	r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: p.member.Token})
	w := httptest.NewRecorder()
	loadRigDelivery(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("member delivery status %d", w.Code)
	}
	// Progress is computed asynchronously from the committed outbox.
	if !s.goWorker(func(ctx context.Context) { s.runPostCommitWork(ctx, s.runPostCommitJob) }) {
		t.Fatal("post-commit worker did not start")
	}
	d.startAt.Store(time.Now().UnixNano())
	vu := &loadRigVU{client: loadRigClient(admin, bases, transport, 0), random: rand.New(rand.NewPCG(3, 6))}
	for turn := range 2 {
		vu.base = bases[turn]
		if !p.observeProgress(t.Context(), d, vu, bases[1-turn], 1-turn) {
			t.Errorf("progress turn %d failed", turn)
		}
		vu.base = bases[turn]
		if !p.observeSearch(t.Context(), d, vu, bases[1-turn], turn) {
			t.Errorf("search turn %d failed", turn)
		}
		vu.base = bases[turn]
		if !p.revoke(t.Context(), d, vu) {
			t.Errorf("revocation turn %d failed", turn)
		}
	}
	if p.leaked != 0 || p.torn != 0 || p.paired != 2 || p.revocations != 2 {
		t.Errorf("counts %+v", p.counts())
	}
	if t.Failed() {
		for name, stats := range d.stats {
			t.Logf("%s codes %v", name, stats.codes)
		}
	}
}

func TestLoadRigProbeCoverage(t *testing.T) {
	p := &loadRigProbes{}
	check := func(known bool, bad int64) {
		t.Helper()
		g := loadRigGate(nil, nil)
		p.measure(&g)
		if (g.UnauthorisedOrTornReads != nil) != (known || bad > 0) || g.UnauthorisedOrTornReads != nil && *g.UnauthorisedOrTornReads != bad {
			t.Fatal("wrong access verdict")
		}
		if (g.DerivedStaleness["search"] != nil) != known {
			t.Fatal("wrong search verdict")
		}
	}
	check(false, 0)
	for i := 1; i <= loadRigGateMinRequests; i++ {
		p.progress = append(p.progress, float64(i))
		p.search = append(p.search, float64(i))
		p.revocations++
		p.paired++
	}
	check(true, 0)
	p.incomplete[2]++
	check(false, 0)
	p.leaked++
	p.torn++
	check(false, 2)
}

func TestLoadRigProbeReadDenial(t *testing.T) {
	for _, code := range []int{200, 404, 500, 503} {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) })
		transport := loadRigSnapshotTransport{"replica.test": handler}
		p := &loadRigProbes{memberClient: &http.Client{Transport: transport}}
		d := &loadRigDriver{stats: map[string]*loadRigOpStats{}}
		vu := &loadRigVU{base: "http://replica.test"}
		if ok := p.denied(t.Context(), d, vu, "/private"); ok != (code == 404) || (p.leaked > 0) != (code == 200) {
			t.Errorf("code %d leaked %d", code, p.leaked)
		}
		sum := loadRigSummarize([]*loadRigOpStats{d.opStats("probe.revoked")}, 1)
		g := loadRigGate(map[string]loadRigSummary{"probe.revoked": sum}, nil)
		p.measure(&g)
		if (code == 404 && g.FailedRequests != 0) || (code != 404 && g.FailedRequests != 1) || (code == 200 && (g.UnauthorisedOrTornReads == nil || *g.UnauthorisedOrTornReads != 1)) {
			t.Errorf("wrong denial verdict for HTTP %d", code)
		}
		if sum.Count != 1 || sum.Codes[strconv.Itoa(code)] != 1 || (sum.Busy503["other-503"] == 1) != (code == 503) {
			t.Errorf("lost HTTP status %d", code)
		}
	}
}

func TestLoadRigProbeEndpoints(t *testing.T) {
	local := "http://127.0.0.1:8123"
	if !loadRigProbeEndpoints([]string{local, "http://127.0.0.1:8124"}) {
		t.Fatal("rejected local replicas")
	}
	for _, base := range []string{local, "http://192.0.2.1:8124", "http://127.0.0.1:8124/other", "http://remote@127.0.0.1:8124", "http://localhost:8124", "http://127.0.0.1:8124?other=1"} {
		if loadRigProbeEndpoints([]string{local, base}) {
			t.Errorf("accepted %q", base)
		}
	}
}

func TestLoadRigProbeLateVisibility(t *testing.T) {
	start := time.Now().Add(-10 * time.Second)
	if ms, ok := loadRigVisible(t.Context(), start, time.Second, func() (bool, bool) { return true, true }); !ok || ms < 10000 {
		t.Fatal("lost late observation")
	}
	if _, ok := loadRigVisible(t.Context(), start, time.Second, func() (bool, bool) { return false, true }); ok {
		t.Fatal("reported a sample without seeing the update")
	}
}
