package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"

	"github.com/coder/websocket"
)

func liveEditSocket(t *testing.T, f scalePlatformFixture, host *httptest.Server, observe func(string)) *websocket.Conn {
	t.Helper()
	if observe != nil {
		handler := host.Config.Handler
		host = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r.WithContext(store.WithSQLStatementObserver(r.Context(), observe)))
		}))
		t.Cleanup(host.Close)
	}
	address := "ws" + strings.TrimPrefix(host.URL, "http") + "/api/realtime/socket?workspace=" + url.QueryEscape(f.data.Workspace.URLKey) + "&clientId=live-editor"
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	socket, _, err := websocket.Dial(ctx, address, &websocket.DialOptions{HTTPClient: f.admin})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { socket.CloseNow() })
	return socket
}

func liveEditDocument(t *testing.T, f scalePlatformFixture, title string) string {
	t.Helper()
	return authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
		map[string]string{"title": title}, f.data.Workspace.URLKey, http.StatusCreated).ID
}

func liveDescriptionID(issue domain.Issue) string {
	if issue.DocumentContent != nil && issue.DocumentContent.ID != "" {
		return issue.DocumentContent.ID
	}
	return "document_content_" + issue.ID
}

func peerDescriptionEditor(t *testing.T, f *streamCredentialFixture) (*websocket.Conn, string) {
	t.Helper()
	authRequest[domain.Issue](t, f.admin, http.MethodGet, f.peers.second.URL+"/api/issue-records/"+f.issue.ID, nil, f.workspace, http.StatusOK)
	socket := liveEditSocket(t, f.scalePlatformFixture, f.peers.second, nil)
	id := liveDescriptionID(f.issue)
	if joinIssueDescription(t, socket, f.issue.ID, id).ReadOnly {
		t.Fatal("expected an editable description")
	}
	return socket, id
}

func TestLiveEditWorkspaceRefreshRetry(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
	f := newStreamCredentialFixture(t)
	socket, id := peerDescriptionEditor(t, f)
	peer := f.peers.servers[1]
	if err := peer.store.CloseDatabasePoolForTesting(); err != nil {
		t.Fatal(err)
	}
	if err := peer.ensureCurrentWorkspace(t.Context(), f.workspace); !databaseReadUnavailable(err) {
		t.Fatalf("expected a retryable refresh error, got %v", err)
	}
	start := time.Now()
	peer.queueAllSocketAccessChecks()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, data, err := socket.Read(ctx)
	var notice struct{ Type, DocumentID string }
	_ = json.Unmarshal(data, &notice)
	if code := websocket.CloseStatus(err); code != websocket.StatusTryAgainLater {
		t.Fatalf("refresh after %s: notice=%q joined document=%t close=%d, want retry close 1013", time.Since(start), notice.Type, notice.DocumentID == id, code)
	}
}

func TestLiveEditPeerLifecycleNotices(t *testing.T) {
	for _, action := range []string{"archive", "delete"} {
		t.Run(action, func(t *testing.T) {
			f := newStreamCredentialFixture(t)
			socket, id := peerDescriptionEditor(t, f)
			epoch := func() string {
				t.Helper()
				value, err := f.peers.stores[1].AuthzEpoch(t.Context(), f.data.Workspace.ID)
				if err != nil {
					t.Fatal(err)
				}
				return value
			}
			before := epoch()
			path := f.host.URL + "/api/issue-records/" + f.issue.ID
			start := time.Now()
			if action == "archive" {
				authRequest[domain.Issue](t, f.admin, http.MethodPatch, path, map[string]bool{"archived": true}, f.workspace, http.StatusOK)
			} else {
				authRequest[any](t, f.admin, http.MethodDelete, path, nil, f.workspace, http.StatusNoContent)
			}
			t.Logf("%s returned in %s, epoch changed=%t", action, time.Since(start), epoch() != before)
			if action == "archive" {
				if notice := expectSocketNoticeWithin(t, socket, "document.access", id, 3*time.Second); notice["readOnly"] != true {
					t.Fatal("expected read-only access")
				}
			} else {
				expectDocumentRevoked(t, socket, id)
			}
			t.Logf("%s request to peer notice: %s", action, time.Since(start))
		})
	}
}

// The session check already holds a SQLite snapshot when the append
// pauses at the generation read. Other databases can see the new epoch.
func TestLiveEditConcurrentDocumentPolicy(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			id := liveEditDocument(t, f, "Current document")
			other := liveEditDocument(t, f, "Other document")
			var armed atomic.Bool
			entered, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			socket := liveEditSocket(t, f, f.host, func(query string) {
				if strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?") && armed.CompareAndSwap(true, false) {
					close(entered)
					<-resume
				}
			})
			if joinBodyDeltas(t, socket, id, "").ReadOnly {
				t.Fatal("expected an editor")
			}
			before, err := repo.DocumentBodySocketEpoch(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			_, data := encodeBodyTestState(t, "Notes from the editor")
			updateID := newCollaborationID()
			frame := encodeCollaborationFrame(collaborationUpdateFrame, id, updateID, data)
			armed.Store(true)
			writeSocket(t, socket, websocket.MessageBinary, frame)
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("append did not reach generation check")
			}
			authRequest[[]domain.DocumentPermission](t, f.admin, http.MethodPut, f.host.URL+"/api/documents/"+other+"/permissions", map[string]any{
				"permissions": []map[string]string{{"subjectType": "workspace", "role": "viewer"}},
			}, workspace, http.StatusOK)
			if current, err := repo.DocumentBodySocketEpoch(t.Context(), workspace); err != nil || current == before {
				t.Fatalf("expected a new policy epoch, err=%v", err)
			}
			start := time.Now()
			release()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			kind, raw, err := socket.Read(ctx)
			if err != nil {
				elapsed := time.Since(start)
				rows, readErr := repo.DocumentCollaborationUpdates(t.Context(), workspace, id)
				if readErr != nil {
					t.Fatal(readErr)
				}
				t.Errorf("after policy change: close=%d in %s, stored updates=%d, want acknowledgement on same socket", websocket.CloseStatus(err), elapsed, len(rows))
				start = time.Now()
				socket = liveEditSocket(t, f, f.host, nil)
				if joinBodyDeltas(t, socket, id, "").ReadOnly {
					t.Fatal("editor lost access")
				}
				writeSocket(t, socket, websocket.MessageBinary, frame)
				assertUpdateFrame(t, socket, id, updateID, data)
				t.Logf("immediate redial through replay acknowledgement: %s", time.Since(start))
			} else if kind != websocket.MessageBinary || !bytes.Equal(raw, frame) {
				t.Fatal("expected the editor's update echo")
			}
			rows, err := repo.DocumentCollaborationUpdates(t.Context(), workspace, id)
			if err != nil || len(rows) != 1 || rows[0].ID != updateID || !bytes.Equal(rows[0].Data, data) {
				t.Fatalf("expected one durable copy of the edit, rows=%d, err=%v", len(rows), err)
			}
		})
	}
}

// Register another document after the policy check, without changing the
// epoch. SQLite must start a fresh transaction to record the edit.
func TestLiveEditConcurrentRegistration(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			id := liveEditDocument(t, f, "Current document")
			other := liveEditDocument(t, f, "Other document")
			var attempts atomic.Int32
			socket := liveEditSocket(t, f, f.host, func(query string) {
				if strings.HasPrefix(query, "INSERT INTO document_body_delta_receipts") && attempts.Add(1) == 1 {
					if err := repo.RegisterDocumentBodyGeneration(t.Context(), workspace, other, other, nil); err != nil {
						t.Error(err)
					}
				}
			})
			if joinBodyDeltas(t, socket, id, "").ReadOnly {
				t.Fatal("expected an editor")
			}
			_, data := encodeBodyTestState(t, "Concurrent registration")
			updateID := newCollaborationID()
			writeSocket(t, socket, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, id, updateID, data))
			assertUpdateFrame(t, socket, id, updateID, data)
			if n := attempts.Load(); n == 0 || driver == "sqlite" && n < 2 {
				t.Fatalf("receipt attempts=%d", n)
			}
			rows, err := repo.DocumentCollaborationUpdates(t.Context(), workspace, id)
			if err != nil || len(rows) != 1 || rows[0].ID != updateID || !bytes.Equal(rows[0].Data, data) {
				t.Fatalf("expected one durable copy of the edit, rows=%d, err=%v", len(rows), err)
			}
		})
	}
}

// Keep the write pool occupied with transactions paused before their first
// read. A repeated registration opens one only to add a missing seed, after an
// initial read outside it. Cancel all of them before any can complete.
func holdLiveEditPool(t *testing.T, repo *store.SQLiteStore, workspace, record string) func() {
	t.Helper()
	size := repo.TelemetryStats(true).DB[0].MaxOpen
	if size < 1 {
		t.Fatal("expected a bounded SQL pool")
	}
	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	release := sync.OnceFunc(func() {
		cancel()
		workers.Wait()
	})
	t.Cleanup(release)
	ready := make(chan struct{}, size)
	for range size {
		workers.Go(func() {
			first := true
			observed := store.WithSQLStatementObserver(ctx, func(string) {
				if first {
					first = false
					return
				}
				ready <- struct{}{}
				<-ctx.Done()
			})
			if err := repo.RegisterDocumentBodyGeneration(observed, workspace, record, record, []byte("held")); ctx.Err() == nil {
				t.Errorf("unexpected end of pool reservation: %v", err)
			}
		})
	}
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for range size {
		select {
		case <-ready:
		case <-timer.C:
			t.Fatal("could not reserve the write pool")
		}
	}
	return release
}

func TestLiveEditFrameSQLDeadline(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			id := liveEditDocument(t, f, "Frame deadline")
			socket := liveEditSocket(t, f, f.host, nil)
			if joinStandaloneDocument(t, socket, id).ReadOnly {
				t.Fatal("expected an editor")
			}
			_, data := encodeBodyTestState(t, "First edit")
			first := newCollaborationID()
			writeSocket(t, socket, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, id, first, data))
			assertUpdateFrame(t, socket, id, first, data)

			_, next := encodeBodyTestState(t, "Next edit")
			frame := encodeCollaborationFrame(collaborationUpdateFrame, id, newCollaborationID(), next)
			release := holdLiveEditPool(t, repo, workspace, id)
			defer release()
			before := repo.TelemetryStats(true).DB[0]
			start := time.Now()
			writeSocket(t, socket, websocket.MessageBinary, frame)
			// Bound the fixture independently of the socket. A client read
			// timeout would close the socket and mask a late acknowledgement.
			timer := time.AfterFunc(realtimeWriteTimeout+time.Second, release)
			defer timer.Stop()
			ctx, cancel := context.WithTimeout(t.Context(), realtimeWriteTimeout+4*time.Second)
			defer cancel()
			kind, raw, err := socket.Read(ctx)
			elapsed := time.Since(start)
			release()
			if repo.TelemetryStats(true).DB[0].WaitCount <= before.WaitCount {
				t.Fatal("no SQL connection wait observed")
			}
			if websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
				t.Errorf("response after %s: late echo=%t close=%d, want retry close 1013", elapsed, kind == websocket.MessageBinary && bytes.Equal(raw, frame), websocket.CloseStatus(err))
			}
			rows, err := repo.DocumentCollaborationUpdates(t.Context(), workspace, id)
			if err != nil || len(rows) != 1 || rows[0].ID != first || !bytes.Equal(rows[0].Data, data) {
				t.Fatalf("expected only the acknowledged first edit, rows=%d, err=%v", len(rows), err)
			}
		})
	}
}

// Count only the request's statements through the log insert. The socket
// writer independently checks each recipient before delivering the echo.
func TestLiveEditAcknowledgedUpdates(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			for _, mode := range []string{"description", "document", "body"} {
				t.Run(mode, func(t *testing.T) {
					var statements, throughInsert atomic.Int64
					socket := liveEditSocket(t, f, f.host, func(query string) {
						count := statements.Add(1)
						if strings.HasPrefix(query, "INSERT INTO document_collaboration_updates") {
							throughInsert.Store(count)
						}
					})
					var id, issueID string
					switch mode {
					case "description":
						issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
							map[string]string{"title": "Shared description", "teamId": f.data.Teams[0].ID}, workspace, http.StatusCreated)
						id, issueID = liveDescriptionID(issue), issue.ID
					case "document":
						id = liveEditDocument(t, f, "Shared document")
					case "body":
						id = liveEditDocument(t, f, "Shared body")
					}
					listener := liveEditSocket(t, f, f.host, nil)
					for _, conn := range []*websocket.Conn{socket, listener} {
						var joined collaborationSyncMessage
						switch mode {
						case "description":
							joined = joinIssueDescription(t, conn, issueID, id)
						case "document":
							joined = joinStandaloneDocument(t, conn, id)
						case "body":
							joined = joinBodyDeltas(t, conn, id, "")
						}
						if joined.ReadOnly || joined.BodyDeltas != (mode == "body") {
							t.Fatal("unexpected editor mode")
						}
					}
					updateID := newCollaborationID()
					_, data := encodeBodyTestState(t, "Shared notes")
					statements.Store(0)
					start := time.Now()
					writeSocket(t, socket, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, id, updateID, data))
					assertUpdateFrame(t, socket, id, updateID, data)
					t.Logf("echo in %s, observed SQL through insert=%d", time.Since(start), throughInsert.Load())
					assertUpdateFrame(t, listener, id, updateID, data)
					rows, err := repo.DocumentCollaborationUpdates(t.Context(), workspace, id)
					if err != nil || len(rows) != 1 || rows[0].ID != updateID || !bytes.Equal(rows[0].Data, data) {
						t.Fatalf("acknowledged edit differs from recovery log, rows=%d, err=%v", len(rows), err)
					}
				})
			}
		})
	}
}
