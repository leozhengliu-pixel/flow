package main

import (
	"context"
	"net/http"
	"slices"
	"testing"
)

func TestListReadEffectiveRequests(t *testing.T) {
	mux := http.NewServeMux()
	for _, route := range []string{"issue-records/search-ids", "resource-windows/trash"} {
		mux.HandleFunc("GET /api/"+route, func(http.ResponseWriter, *http.Request) {})
	}
	for _, tc := range []struct {
		query string
		want  []int64
	}{
		{"issue-records/search-ids?q=sample", []int64{5000}},
		{"issue-records/search-ids?q=sample&limit=0", []int64{5000}},
		{"issue-records/search-ids?q=sample&limit=1", []int64{1}},
		{"issue-records/search-ids?q=sample&limit=101", []int64{101}},
		{"issue-records/search-ids?q=sample&limit=20000", []int64{20000}},
		{"issue-records/search-ids?q=sample&limit=20001", []int64{5000}},
		{"resource-windows/trash?limit=50", []int64{50}},
		{"resource-windows/trash?resourceId=&limit=50", []int64{50}},
		{"resource-windows/trash?resourceId=doc", nil},
	} {
		b := &listProbe{memoryTokenBuckets: newMemoryTokenBuckets()}
		s := &server{apiRateLimiter: newAPIRateLimiter(defaultAPIRateLimitConfig(), b)}
		r := listReadRequest("/api/"+tc.query, "session")
		ctx := context.WithValue(r.Context(), coldAuthorizationMuxKey{}, mux)
		ctx = context.WithValue(ctx, readRateRetryKey{r.URL}, &issueReadRetry{})
		for range 2 {
			s.countAPIList(r.WithContext(ctx))
		}
		if !slices.Equal(b.rows, tc.want) {
			t.Errorf("%s counted %v, want %v", tc.query, b.rows, tc.want)
		}
	}
}
