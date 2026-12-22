//go:build loadtest

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"flow/api/internal/coordination"

	"flow/api/internal/domain"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

func TestLoadRigIssueDetailCost(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo, err := store.OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	url := f.host.URL + "/api/issue-records"
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, url,
		map[string]string{"title": "detail timing", "teamId": f.data.Teams[0].ID}, ws, http.StatusCreated)
	// The non-coordinated handler does not pin a snapshot.
	before := loadRigSnapshot().Counters
	authRequest[domain.Issue](t, f.admin, http.MethodGet, url+"/"+issue.ID, nil, ws, http.StatusOK)
	f.host.Close()
	peer, err := store.OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	redis := miniredis.RunT(t)
	coord, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: "detail-cost", ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coord.Close() })
	svc := &server{store: peer, coordinator: coord, uploadPath: t.TempDir()}
	svc.coordinationStarted.Store(true)
	host := httptest.NewServer(newTestHandler(t, svc))
	t.Cleanup(host.Close)
	if err := svc.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	url = host.URL + "/api/issue-records"
	authRequest[any](t, f.admin, http.MethodGet, url+"/missing-detail-id", nil, ws, http.StatusNotFound)
	if n := loadRigSnapshot().Counters["issueDetail.count"] - before["issueDetail.count"]; n != 0 {
		t.Fatalf("incomplete detail counted %d", n)
	}
	for _, id := range []string{issue.ID, issue.Identifier} {
		got := authRequest[domain.Issue](t, f.admin, http.MethodGet, url+"/"+id, nil, ws, http.StatusOK)
		if got.ID != issue.ID {
			t.Fatal("detail mismatch")
		}
	}
	after := loadRigSnapshot().Counters
	if n := after["issueDetail.count"] - before["issueDetail.count"]; n != 2 {
		t.Fatalf("complete details %d", n)
	}
	var sum int64
	for _, stage := range []string{"beforeHandler", "query", "record", "projection"} {
		key := "issueDetail." + stage + "Nanos"
		delta := after[key] - before[key]
		if _, exists := before[key]; !exists || delta < 0 {
			t.Fatalf("invalid stage %s delta %d", key, delta)
		}
		sum += delta
	}
	if total := after["issueDetail.totalNanos"] - before["issueDetail.totalNanos"]; total != sum || total <= 0 {
		t.Fatalf("stages %d total %d", sum, total)
	}
}
