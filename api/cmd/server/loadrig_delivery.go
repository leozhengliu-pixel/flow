//go:build loadtest

package main

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Only the load-test build's separate loopback listener can reach this
// handler. A disposable copy of the seed contains one credential-free
// connection. The driver cannot specify the provider, connection or result.
const (
	loadRigDeliveryPath  = "/probe/chat-delivery"
	loadRigDeliveryRoute = "POST " + loadRigDeliveryPath
	loadRigWorkspace     = "test-workspace"
	loadRigChatID        = "chat_loadrig_delivery"
	loadRigChatApp       = "loadrig-fake-app"
)

var loadRigReplica atomic.Pointer[server]

func loadRigDelivery(w http.ResponseWriter, r *http.Request) {
	s := loadRigReplica.Load()
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	host, _, hostErr := net.SplitHostPort(r.Host)
	if err != nil || !net.ParseIP(remote).IsLoopback() || hostErr != nil || !net.ParseIP(host).IsLoopback() ||
		s == nil || s.authDisabled ||
		r.Method != http.MethodPost || r.URL.Path != loadRigDeliveryPath || r.URL.RawQuery != "" ||
		r.ContentLength != 0 || r.Header.Get("X-Workspace-Key") != loadRigWorkspace ||
		r.Header.Get("Authorization") != "" || r.Header.Get("Origin") != "" {
		http.NotFound(w, r)
		return
	}
	s.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("provider", "lark")
		// The chat settings check needs the same cold read permission as
		// an interactive connection change. Do not pass it to the writer.
		data, ok := s.chatSession(w, r.WithContext(store.WithColdWork(r.Context(), "load rig chat policy")), true)
		if !ok {
			return
		}
		user := authUser(r)
		if workspaceKey(r) != loadRigWorkspace || data.Workspace.URLKey != loadRigWorkspace ||
			user.ID != data.Viewer.ID || user.Email != "admin@example.test" || !workspaceAdminRole(data.ViewerRole) {
			http.Error(w, "not a fixture admin", http.StatusForbidden)
			return
		}
		ctx, cancel := context.WithTimeout(coordination.WithRoute(r.Context(), loadRigDeliveryRoute), 5*time.Second)
		defer cancel()
		item, err := s.store.ChatIntegrationByID(ctx, "lark", loadRigChatID)
		if err != nil || !loadRigDeliveryFixture(item) {
			http.Error(w, "missing fixture connection", http.StatusConflict)
			return
		}
		// Use the real provider configuration lock and health writer, with
		// a simulated successful delivery. A missing row can return nil.
		var wrote atomic.Bool
		ctx = store.WithSQLStatementObserver(ctx, func(q string) {
			if strings.HasPrefix(q, "UPDATE workspace_metadata_records ") || strings.HasPrefix(q, "INSERT INTO workspace_metadata_records") {
				wrote.Store(true)
			}
		})
		if err := s.recordChatDeliveryResultLocked(ctx, item, nil); err != nil || !wrote.Load() {
			http.Error(w, "delivery health write failed", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(w, r)
}

func loadRigDeliveryFixture(item domain.ChatIntegrationRecord) bool {
	return item.WorkspaceKey == loadRigWorkspace && item.ConnectionID == loadRigChatID &&
		item.Provider == "lark" && item.AppID == loadRigChatApp && item.Connected && item.TenantKey == "" && item.BotOpenID == ""
}
