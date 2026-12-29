package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	appconfig "flow/api/internal/config"
)

func checkInvalidPath(t *testing.T, handler http.Handler, method, target string) {
	t.Helper()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(method, target, nil))
	var body apiErrorBody
	if w.Code != http.StatusBadRequest || json.Unmarshal(w.Body.Bytes(), &body) != nil ||
		body.Code != "invalid_path" || body.Error == "" || body.Type != apiErrorInvalidInput ||
		body.RequestID == "" || body.RequestID != w.Header().Get("X-Request-ID") || w.Header().Get("Location") != "" {
		t.Errorf("%s %s: want invalid_path JSON with request ID, got %d %.200s", method, target, w.Code, w.Body.String())
	}
}

func TestPathGuardListeners(t *testing.T) {
	s := &server{store: scaleTestStore(t), staticPath: webBuild(t, "app.js"), uploadPath: t.TempDir()}
	handler := newTestHandler(t, s)
	for _, target := range []string{"/api/./live", "/api/projects/a%252Fb", "/uploads/..%2Fname", "/assets/app.js;v", "/space/a'b"} {
		checkInvalidPath(t, handler, "GET", target)
	}
	s.coding = &codingServices{config: appconfig.CodingConfig{RuntimeAddr: "127.0.0.1:0"}}
	runtime, _, err := s.serveCodingRuntime(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected runtime dispatch")
	}))
	if err != nil || runtime == nil {
		t.Fatalf("runtime listener: %v", err)
	}
	defer s.drainHTTP(runtime)
	for _, target := range []string{"/internal/coding-runtime/./bootstrap", "/internal/llm-proxy/%5c", "/api/health;v"} {
		checkInvalidPath(t, runtime.Handler, "GET", target)
	}
}
