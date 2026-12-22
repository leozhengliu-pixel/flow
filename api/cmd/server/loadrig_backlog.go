//go:build loadtest

package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"time"

	"flow/api/internal/store"
)

const loadRigBacklogPath = "/probe/post-commit-backlog"

type loadRigBacklogSample struct {
	PID   int                      `json:"pid"`
	At    time.Time                `json:"at"`
	Queue *store.PostCommitBacklog `json:"queue"`
}

// The load rig has one disposable workspace. Do not accept arbitrary
// workspace keys, credentials or query options on the diagnostic listener.
func loadRigBacklog(w http.ResponseWriter, r *http.Request) {
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	host, _, hostErr := net.SplitHostPort(r.Host)
	if err != nil || hostErr != nil || !net.ParseIP(remote).IsLoopback() || !net.ParseIP(host).IsLoopback() ||
		r.Method != http.MethodGet || r.URL.Path != loadRigBacklogPath || r.URL.RawQuery != "" || r.URL.ForceQuery ||
		r.ContentLength != 0 || r.Header.Get("X-Workspace-Key") != loadRigWorkspace ||
		r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Origin") != "" {
		http.NotFound(w, r)
		return
	}
	s := loadRigReplica.Load()
	if s == nil || s.store == nil {
		http.Error(w, "replica unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	now := time.Now().UTC()
	queue, err := s.store.SamplePostCommitBacklog(ctx, loadRigWorkspace, now)
	if err != nil || ctx.Err() != nil || queue == nil {
		http.Error(w, "checkpoint unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(loadRigBacklogSample{PID: os.Getpid(), At: now, Queue: queue})
}
