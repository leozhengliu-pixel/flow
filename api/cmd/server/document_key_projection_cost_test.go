package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestDocumentKeyProjectionCost(t *testing.T) {
	key := domain.APIKey{ID: "test", CreatorID: "viewer", TeamRestriction: "selected", TeamIDs: []string{"t0", "t1", "t2"}, Scopes: []string{"read", "write"}}
	r := httptest.NewRequest(http.MethodGet, "/api/bootstrap", nil)
	r = r.WithContext(context.WithValue(r.Context(), apiKeyContextKey{}, key))
	// Keep the construction and collection of the fixture outside the measured call.
	const samples = 6
	const kept = 102
	var elapsed, allocations, bytes, pauses [samples]uint64
	for n := -1; n < samples; n++ {
		data := domain.Bootstrap{Viewer: domain.User{ID: "viewer", Active: true}, ViewerRole: "admin", TeamSettings: map[string]domain.TeamSettings{}}
		for i := 0; i < 300; i++ {
			id := fmt.Sprintf("t%d", i)
			data.Teams = append(data.Teams, domain.Team{ID: id})
			data.TeamSettings[id] = domain.TeamSettings{Access: "public"}
		}
		for i := 0; i < 12000; i++ {
			team := data.Teams[i%300].ID
			doc := domain.Document{ID: fmt.Sprintf("doc%d", i), Creator: domain.User{ID: "other"}, TeamIDs: []string{team}, Permissions: []domain.DocumentPermission{{SubjectType: "team", SubjectID: team, Role: "editor"}}}
			if i < 10000 {
				data.Documents = append(data.Documents, doc)
			} else {
				raw, err := json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				data.Trash = append(data.Trash, domain.TrashEntry{ID: "entry" + doc.ID, ResourceType: "document", ResourceID: doc.ID, TeamIDs: []string{team}, Payload: raw})
			}
		}
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		filterBootstrapForAPIKey(&data, r)
		ns := uint64(time.Since(start))
		runtime.ReadMemStats(&after)
		if len(data.Documents) != kept || len(data.Trash) != 18 {
			t.Fatalf("unexpected projection %d %d", len(data.Documents), len(data.Trash))
		}
		if n >= 0 {
			elapsed[n] = ns
			allocations[n] = after.Mallocs - before.Mallocs
			bytes[n] = after.TotalAlloc - before.TotalAlloc
			pauses[n] = after.PauseTotalNs - before.PauseTotalNs
		}
		runtime.KeepAlive(data)
	}
	median := func(values [samples]uint64) uint64 {
		slices.Sort(values[:])
		return (values[samples/2-1] + values[samples/2]) / 2
	}
	allocs, size := median(allocations), median(bytes)
	t.Logf("projection median %s, %d allocations, %d bytes, GC pause %s", time.Duration(median(elapsed)), allocs, size, time.Duration(median(pauses)))
	// Main used 398 allocations and 111248 bytes. Allow two allocations per
	// retained document and fixed space for the shared policy and role map.
	const maxAllocs, maxBytes = 398 + 2*kept + 50, 111248 + 200000
	if allocs > maxAllocs || size > maxBytes {
		t.Fatalf("projection used %d allocations and %d bytes, limits %d and %d", allocs, size, maxAllocs, maxBytes)
	}
}
