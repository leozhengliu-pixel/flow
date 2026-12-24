package main

import (
	"context"
	"net/http"
	"testing"
	"time"

	"flow/api/internal/store"
)

func TestDocumentSaveCatchUpWorker(t *testing.T) {
	for _, mode := range []string{"shutdown", "retry", "reader", "exhausted"} {
		t.Run(mode, func(t *testing.T) {
			repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
			f := resourceAccessScaleFixture(t, repo)
			ws := f.data.Workspace.URLKey
			d := newDocumentSaves(t, f.admin, f.host, ws, f.data.Teams[0].ID)
			sign, _ := d.session(f.admin)
			if err := repo.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			if w := d.save(t.Context(), sign, `{"title":"Warm"}`); w.Code != http.StatusOK {
				t.Fatalf("warm save status %d", w.Code)
			}
			s := f.service
			miss := func(body string) (*workspaceReload, func()) {
				t.Helper()
				var unlock func()
				defer store.SetResidentWriteBeforeCommitForTesting(func() {
					if unlock == nil {
						unlock = repo.HoldWriteLockForTesting()
						t.Cleanup(unlock)
					}
				})()
				w := d.save(t.Context(), sign, body)
				if w.Code != http.StatusOK || unlock == nil || !repo.WorkspaceUnpublished(ws) {
					t.Fatalf("save status %d, marked %t", w.Code, repo.WorkspaceUnpublished(ws))
				}
				v := &s.workspaceVersions
				v.mu.Lock()
				load := v.loading[ws]
				v.mu.Unlock()
				if load == nil {
					t.Fatal("save did not start a shared refresh")
				}
				return load, unlock
			}
			load, unlock := miss(`{"title":"Committed"}`)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if mode == "shutdown" {
				if err := s.Shutdown(ctx); err != nil {
					t.Fatal(err)
				}
				select {
				case <-load.done:
				default:
					t.Fatal("refresh outlived shutdown")
				}
				if !repo.WorkspaceUnpublished(ws) {
					t.Fatal("shutdown cleared the mark")
				}
				return
			}
			if mode == "exhausted" {
				select {
				case <-load.done:
				case <-ctx.Done():
					t.Fatal("refused refresh did not stop")
				}
				if !repo.WorkspaceUnpublished(ws) {
					t.Fatal("refused refresh cleared the mark")
				}
				unlock()
				prior := load
				load, unlock = miss(`{"title":"Another save"}`)
				if load == prior {
					t.Fatal("next save did not start a new refresh")
				}
			}
			if mode == "reader" {
				wait := &reloadWaitContext{Context: ctx, waiting: make(chan struct{})}
				done := make(chan error, 1)
				go func() { done <- s.refreshUnpublishedWorkspace(wait, ws) }()
				select {
				case <-wait.waiting:
				case <-ctx.Done():
					t.Fatal("reader did not join")
				}
				unlock()
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal("reader did not finish")
				}
			} else {
				unlock()
			}
			select {
			case <-load.done:
			case <-ctx.Done():
				t.Fatal("refresh did not finish")
			}
			if load.err != nil || repo.WorkspaceUnpublished(ws) {
				t.Fatalf("marked %t after refresh: %v", repo.WorkspaceUnpublished(ws), load.err)
			}
			before := store.ResidentWriteStatsForTesting()["installed-copy.used"]
			if w := d.save(ctx, sign, `{"title":"Next"}`); w.Code != http.StatusOK || store.ResidentWriteStatsForTesting()["installed-copy.used"] != before+1 {
				t.Fatalf("next save status %d, expected installed copy", w.Code)
			}
		})
	}
}
