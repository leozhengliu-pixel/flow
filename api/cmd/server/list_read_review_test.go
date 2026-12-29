package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

type reviewListBackend struct {
	*memoryTokenBuckets
	calls           int
	pinned, bounded bool
}

func (b *reviewListBackend) CountList(ctx context.Context, keys []string, rows int64, now time.Time, window time.Duration) ([]int64, error) {
	b.calls++
	if a, ok := ctx.Value(issueReadSnapshotKey{}).(*issueReadAttempt); ok && a.detached == nil {
		b.pinned = true
	}
	deadline, ok := ctx.Deadline()
	b.bounded = ok && time.Until(deadline) <= 100*time.Millisecond
	return nil, context.DeadlineExceeded
}

func TestListReadReviewAdmission(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	b := &reviewListBackend{memoryTokenBuckets: newMemoryTokenBuckets()}
	s := &server{store: f.repository, coordinator: reviewListRedis(t, miniredis.RunT(t)), apiRateLimiter: newAPIRateLimiter(defaultAPIRateLimitConfig(), b)}
	mux := http.NewServeMux()
	var pinned bool
	mux.HandleFunc("GET /api/projects", func(w http.ResponseWriter, r *http.Request) {
		pinned = pinnedProjectList(r)
		s.listProjectRecords(w, r)
	})
	w := serveWorkspaceReadRetry(s, mux, scaleSmallReadRequest(f, "/api/projects?limit=100"))
	if w.Code != 200 || !pinned || b.calls != 1 {
		t.Fatalf("status %d, pinned handler %t, counter calls %d", w.Code, pinned, b.calls)
	}
	if b.pinned || !b.bounded {
		t.Errorf("counter held snapshot %t, short deadline %t", b.pinned, b.bounded)
	}
}

func reviewListRedis(t *testing.T, redis *miniredis.Miniredis) *coordination.Redis {
	t.Helper()
	c, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: "review-list"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func reviewListDrain(t *testing.T, s *server) {
	b := s.backgroundWork()
	waitForCondition(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.running == 0 })
}

func TestListReadReviewReplicaAudit(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	redis := miniredis.RunT(t)
	now := time.Unix(6005, 0)
	replica := func() *server {
		l := newAPIRateLimiter(defaultAPIRateLimitConfig(), reviewListRedis(t, redis))
		l.now = func() time.Time { return now }
		l.lists.Refuse = true
		l.lists.Signal, l.lists.Refusal, l.lists.WindowSeconds = 202, 303, 60
		return &server{store: f.repository, apiRateLimiter: l, auditLogIP: auditIPOff}
	}
	a, b := replica(), replica()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	for window := 1; window <= 2; window++ {
		for i, s := range []*server{a, b, a, b} {
			want := 200
			if i == 3 {
				want = 429
			}
			if got := serveWorkspaceReadRetry(s, mux, scaleSmallReadRequest(f, "/api/projects?limit=100&q=review-marker")).Code; got != want {
				t.Fatalf("status %d want %d", got, want)
			}
		}
		reviewListDrain(t, a)
		reviewListDrain(t, b)
		counts := map[string]int{}
		for _, e := range auditLogOf(t, f.repository, f.data.Workspace.URLKey) {
			if e.ResourceType != "list_read" || e.Action != "signal" {
				continue
			}
			raw, err := json.Marshal(e)
			if err != nil || strings.Contains(string(raw), "review-marker") || strings.Contains(string(raw), "192.0.2.1") || e.IP != "" {
				t.Fatal("unexpected signal fields")
			}
			counts[fmt.Sprint(e.Metadata["subject"])]++
		}
		if counts["address"] != window || counts["session"] != window || len(counts) != 2 {
			t.Fatalf("window %d subjects %v", window, counts)
		}
		now = now.Add(time.Minute)
	}
}

func TestListReadReviewLocalCapacity(t *testing.T) {
	m := newMemoryTokenBuckets()
	now := time.Unix(6000, 0)
	l := newAPIRateLimiter(defaultAPIRateLimitConfig(), m)
	l.now = func() time.Time { return now }
	l.lists.Refuse, l.lists.Signal, l.lists.Refusal = true, 1, 2
	s := &server{apiRateLimiter: l}
	logs := captureServerLogs(t)
	if listReadResponse(s, listReadRequest("/api/projects", "tracked")).Code != 429 {
		t.Fatal("missing initial refusal")
	}
	for i := len(m.lists); i < 200000; i++ {
		m.lists[strconv.Itoa(i)] = [2]int64{1, 1}
	}
	for i := range 2 {
		now = now.Add(time.Second)
		if listReadResponse(s, listReadRequest("/api/projects", strconv.Itoa(i))).Code != 200 {
			t.Fatal("new subject refused at capacity")
		}
	}
	if len(m.lists) != 200000 || len(m.buckets) != 0 || !m.lastSweep.IsZero() || strings.Count(logs.String(), "at capacity") != 1 {
		t.Errorf("entries %d, hourly entries %d, sweep %v, logs %s", len(m.lists), len(m.buckets), m.lastSweep, logs.String())
	}
	if listReadResponse(s, listReadRequest("/api/projects", "tracked")).Code != 429 {
		t.Fatal("lost tracked subject")
	}
	now = now.Add(600 * time.Second)
	l.lists.Refusal = 101
	if listReadResponse(s, listReadRequest("/api/projects", "tracked")).Code != 200 || len(m.lists) != 2 {
		t.Fatal("window did not rotate")
	}
}

func TestListReadReviewDirectory(t *testing.T) {
	f := newSCIMFixture(t)
	b := &listProbe{memoryTokenBuckets: newMemoryTokenBuckets()}
	l := newAPIRateLimiter(defaultAPIRateLimitConfig(), b)
	l.lists.Signal, l.lists.Refusal = 2, 1000
	l.now = func() time.Time { return time.Unix(6000, 0) }
	s := &server{store: f.repository, apiRateLimiter: l}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /scim/v2/{workspace}/Users", s.scimUsers)
	mux.HandleFunc("GET /scim/v2/{workspace}/Schemas", s.scimSchemas)
	mux.HandleFunc("GET /scim/v2/{workspace}/ResourceTypes", s.scimResourceTypes)
	f.handler = mux
	f.call(t, "GET", "/scim/v2/test-workspace/Users?count=1", nil, 200)
	reviewListDrain(t, s)
	tokens, err := f.repository.ListSCIMTokens(t.Context(), f.seed.Workspace.ID)
	if err != nil || len(tokens) != 1 {
		t.Fatalf("directory identities %d, error %v", len(tokens), err)
	}
	found := false
	for _, e := range auditLogOf(t, f.repository, "test-workspace") {
		if e.ResourceType == "list_read" && e.Metadata["subject"] == "scim" {
			found = true
			if e.ActorType != store.AuditActorSCIM || e.ActorID != tokens[0].ID {
				t.Errorf("SCIM signal lacks provisioning actor")
			}
		}
	}
	if !found {
		t.Error("missing SCIM signal")
	}
	f.call(t, "GET", "/scim/v2/test-workspace/Schemas", nil, 200)
	f.call(t, "GET", "/scim/v2/test-workspace/ResourceTypes", nil, 200)
	if fmt.Sprint(b.rows) != "[1 100 100]" {
		t.Errorf("directory list charges %v", b.rows)
	}
}

func TestListReadReviewServiceAttempt(t *testing.T) {
	for _, kind := range []string{"release", "scim"} {
		b := &listProbe{memoryTokenBuckets: newMemoryTokenBuckets()}
		s := &server{apiRateLimiter: newAPIRateLimiter(defaultAPIRateLimitConfig(), b)}
		path := "/api/release-ci/releases"
		if kind == "scim" {
			path = "/scim/v2/test-workspace/Users"
		}
		r := listReadRequest(path, "")
		r = r.WithContext(context.WithValue(r.Context(), readRateRetryKey{r.URL}, &issueReadRetry{}))
		s.apiRateLimiter.lists.Refuse = true
		s.apiRateLimiter.lists.Signal, s.apiRateLimiter.lists.Refusal = 10, 20
		for range 2 {
			w := httptest.NewRecorder()
			if s.allowList(w, r, "test-workspace", s.countList(r, kind, "test", 20)) || w.Code != 429 {
				t.Errorf("%s decision changed on retry", kind)
			}
		}
		if len(b.rows) != 1 {
			t.Errorf("%s charges per HTTP read %d", kind, len(b.rows))
		}
	}
}

func TestListReadReviewAuditCapacity(t *testing.T) {
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, cfg))
	cfg.MaxOpenConns = 2
	repo := openScaleServerTestStore(t, cfg)
	l := newAPIRateLimiter(defaultAPIRateLimitConfig(), nil)
	l.lists.Signal = 1
	l.now = func() time.Time { return time.Unix(6000, 0) }
	s := &server{store: repo, apiRateLimiter: l}
	logs := captureServerLogs(t)
	defer func() {
		reviewListDrain(t, s)
		if !strings.Contains(logs.String(), `msg="list audit entries dropped" count=9`) {
			t.Error("missing dropped entry count")
		}
	}()
	ws := f.data.Workspace.URLKey
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for range cfg.MaxOpenConns {
		hold, err := repo.BeginIssueReadSnapshot(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		defer hold.Close()
	}
	// Hold the worker even on stores with a separate snapshot pool.
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	s.queueListAudit(1, func(context.Context) {
		close(started)
		<-release
	})
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("list audit worker did not start")
	}
	const sessions = 40
	for i := range sessions {
		r := listReadRequest("/api/projects", strconv.Itoa(i))
		r.Header.Set("X-Workspace-Key", ws)
		if listReadResponse(s, r).Code != 200 {
			t.Fatal("list refused")
		}
	}
	b := s.backgroundWork()
	b.mu.Lock()
	running := b.running
	b.mu.Unlock()
	if running != 1 {
		t.Errorf("%d background jobs for %d sessions with the pool held", running, sessions)
	}
}

func TestListReadReviewOffice(t *testing.T) {
	l := newAPIRateLimiter(defaultAPIRateLimitConfig(), nil)
	l.now = func() time.Time { return time.Unix(6000, 0) }
	s := &server{apiRateLimiter: l}
	logs := captureServerLogs(t)
	l.lists.Refuse = true
	for user := range 105 {
		session := strconv.Itoa(user)
		for _, walk := range []struct{ pages, rows int }{{40, 500}, {202, 100}} {
			for range walk.pages {
				r := listReadRequest("/api/issue-records?limit="+strconv.Itoa(walk.rows), session)
				if listReadResponse(s, r).Code != 200 {
					t.Fatalf("shared address refused session %d", user)
				}
			}
		}
	}
	if strings.Count(logs.String(), "list read signal") != 1 {
		t.Fatal("expected one address signal")
	}
	l.config.Disabled = true
	l.lists.Signal, l.lists.Refusal = 1, 2
	if listReadResponse(s, listReadRequest("/api/teams", "other")).Code != 200 || strings.Count(logs.String(), "list read signal") != 1 {
		t.Fatal("disabled limiter changed the response or emitted a signal")
	}
}
