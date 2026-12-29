package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestStoredDownloadPreflight(t *testing.T) {
	const origin = "https://app.example.test"
	h := newTestHandler(t, &server{store: selectedFixtureStore(t), allowedOrigin: origin})
	for _, prefix := range []string{"/uploads/", "/api/files/signed/"} {
		for _, name := range []string{"plain.txt", "O'Brien;budget.txt"} {
			target := prefix + url.PathEscape("attachment_123_"+name)
			r := httptest.NewRequest(http.MethodOptions, target, nil)
			r.Header.Set("Origin", origin)
			r.Header.Set("Access-Control-Request-Method", http.MethodGet)
			r.Header.Set("Access-Control-Request-Headers", "authorization")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != origin || !strings.Contains(w.Header().Get("Access-Control-Allow-Methods"), "GET") || !strings.Contains(strings.ToLower(w.Header().Get("Access-Control-Allow-Headers")), "authorization") {
				t.Errorf("preflight for %s returned %d, want 204 with download headers", target, w.Code)
			}
		}
	}
	for _, tc := range []struct{ target, origin, method string }{
		{"/uploads/attachment_1_a%27b", "", "GET"},
		{"/uploads/attachment_1_a%27b", origin, ""},
		{"/api/files/signed/attachment_1_a%27b", origin, "HEAD"},
		{"/uploads/attachment_1_a%2Fb%27", origin, "GET"},
		{"/uploads%2Fattachment_1_a%27b", origin, "GET"},
		{"/space/issue-label/a%27b", origin, "GET"},
	} {
		r := httptest.NewRequest(http.MethodOptions, tc.target, nil)
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("Access-Control-Request-Method", tc.method)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest {
			t.Errorf("OPTIONS %+v returned %d, want 400", tc, w.Code)
		}
	}
}
