package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestIntegrationDeliveryRecovery(t *testing.T) {
	f := newScaleDatabase(t)
	var sent atomic.Int32
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sent.Add(1) > 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer dst.Close()
	now := time.Now().UTC()
	old := now.Add(-49 * time.Hour)
	stale := now.Add(-2 * time.Minute)
	items := []domain.IntegrationDelivery{
		{ID: "interrupted", Status: "delivering", CreatedAt: stale, UpdatedAt: stale, Attempts: 1, NextAttemptAt: &stale},
		{ID: "last-attempt", Status: "delivering", CreatedAt: old, UpdatedAt: stale, Attempts: 7},
		{ID: "active", Status: "delivering", CreatedAt: old, UpdatedAt: now},
		{ID: "disconnected", ConnectionID: "gone", Status: "delivering", CreatedAt: old, UpdatedAt: old},
		{ID: "old-pending", Status: "pending", CreatedAt: old, UpdatedAt: old},
		{ID: "old-retry", Status: "failed", Attempts: 1, NextAttemptAt: &stale, CreatedAt: old, UpdatedAt: stale},
		{ID: "recent", Status: "pending", CreatedAt: stale, UpdatedAt: stale},
	}
	for i := range items {
		if items[i].ConnectionID == "" {
			items[i].ConnectionID = "connected"
		}
		items[i].Payload = json.RawMessage("{}")
	}
	if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.delivery", "", nil, func(data *domain.Bootstrap) error {
		data.IntegrationConnections = []domain.IntegrationConnection{{ID: "connected", Provider: "fixture", Status: "connected", Config: map[string]string{"deliveryURL": dst.URL}}}
		data.IntegrationDeliveries = items
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := f.repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), f.key)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{store: view, authDisabled: true}
	s.settingsLastSweep.Store(now.Unix() / 60)
	for range 2 {
		if err := s.processDueDeliveries(store.WithColdWork(t.Context(), "delivery-scheduler"), now); err != nil {
			t.Fatal(err)
		}
	}
	if sent.Load() != 1 {
		t.Errorf("sent %d messages, want only the recent delivery", sent.Load())
	}
	reloadDeliveryWorkspace(t, f.repo, f.key)
	data, ok := f.repo.WorkspaceMetadataFields(f.key, "integrationDeliveries", "integrationConnections")
	if !ok || len(data.IntegrationDeliveries) != len(items) {
		t.Fatal("missing delivery history")
	}
	if len(data.IntegrationConnections) != 1 || data.IntegrationConnections[0].DeliveryAttempts != 1 {
		t.Error("only the new send should count as an attempt")
	}
	for _, d := range data.IntegrationDeliveries {
		want := "failed"
		switch d.ID {
		case "recent":
			want = "delivered"
		case "active":
			want = "delivering"
		}
		if d.Status != want || d.NextAttemptAt != nil || want == "failed" && d.LastError == "" {
			t.Errorf("%s status=%s next=%v error=%q, want %s", d.ID, d.Status, d.NextAttemptAt, d.LastError, want)
		}
	}
	manual, err := s.processIntegrationDelivery(t.Context(), f.key, "old-pending")
	if err != nil || manual.Status != "failed" || manual.LastError != "HTTP 502" || manual.NextAttemptAt != nil || store.IntegrationDeliveryDue(manual, now.Add(time.Hour)) {
		t.Fatalf("manual retry status=%s error=%q next=%v err=%v", manual.Status, manual.LastError, manual.NextAttemptAt, err)
	}
	reloadDeliveryWorkspace(t, f.repo, f.key)
	data, ok = f.repo.WorkspaceMetadataFields(f.key, "integrationDeliveries")
	if !ok {
		t.Fatal("missing delivery history after retry")
	}
	for _, d := range data.IntegrationDeliveries {
		if d.ID == "old-pending" {
			if d.LastError != "HTTP 502" || d.NextAttemptAt != nil {
				t.Errorf("stored manual retry error=%q next=%v", d.LastError, d.NextAttemptAt)
			}
			return
		}
	}
	t.Fatal("missing manually retried delivery")
}
