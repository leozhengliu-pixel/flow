package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/objectstore"
	"flow/api/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type uploadCommitStorage struct {
	objectstore.Store
	key          string
	unbounded    bool
	putErr       error
	afterPut     func()
	beforeDelete func(string)
}

func (o *uploadCommitStorage) Put(ctx context.Context, key string, body io.Reader, mime string) (int64, error) {
	n, err := o.Store.Put(ctx, key, body, mime)
	if err == nil {
		o.key = key
		if o.afterPut != nil {
			o.afterPut()
		}
		err = o.putErr
	}
	return n, err
}

func (o *uploadCommitStorage) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := ctx.Deadline(); !ok {
		o.unbounded = true
	}
	if o.beforeDelete != nil {
		o.beforeDelete(key)
	}
	return o.Store.Delete(ctx, key)
}

func (o *uploadCommitStorage) check(t *testing.T, key string, keep bool) {
	t.Helper()
	if key == "" {
		t.Fatal("missing put")
	}
	r, _, size, err := o.Open(t.Context(), key)
	if err == nil {
		defer r.Close()
	}
	if o.unbounded {
		t.Error("unbounded cleanup")
	}
	if !keep {
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("open after refusal: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	if err != nil || size == 0 || int64(len(b)) != size {
		t.Fatalf("read %d of %d: %v", len(b), size, err)
	}
}

func uploadCommitServer(t *testing.T) (*server, *uploadCommitStorage) {
	t.Helper()
	s := &server{store: selectedFixtureStore(t), authDisabled: true, uploadPath: t.TempDir()}
	objects, err := s.storage()
	if err != nil {
		t.Fatal(err)
	}
	o := &uploadCommitStorage{Store: objects}
	s.objectStore = o
	return s, o
}

func uploadCommitDocument(t *testing.T, s *server) domain.Document {
	t.Helper()
	return requestJSON[domain.Document](t, newTestHandler(t, s), http.MethodPost, "/api/documents", map[string]string{"title": "Upload"}, http.StatusCreated)
}

func loseUploadReply(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	return driver.ErrBadConn
}

func TestDocumentUploadCommit(t *testing.T) {
	s, objects := uploadCommitServer(t)
	doc := uploadCommitDocument(t, s)
	const workspace = "test-workspace"
	for _, name := range []string{"lost", "busy", "rollback", "refused", "cancelled", "install"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			before := func() error {
				calls++
				switch name {
				case "cancelled":
					cancel()
				case "refused":
					return store.ErrAuthForbidden
				}
				return nil
			}
			var commit func(*sql.Tx) error
			switch name {
			case "lost":
				commit = loseUploadReply
			case "busy":
				commit = func(tx *sql.Tx) error {
					if err := tx.Commit(); err != nil {
						return err
					}
					return &pgconn.PgError{SeverityUnlocalized: "FATAL", Code: "40001"}
				}
			case "rollback":
				commit = func(tx *sql.Tx) error {
					if err := tx.Rollback(); err != nil {
						t.Fatal(err)
					}
					return pgx.ErrTxCommitRollback
				}
			}
			if name == "install" {
				// Clear any pending check from an earlier lost reply.
				if err := s.store.RefreshUnpublishedWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
				if s.store.WorkspaceUnpublished(workspace) {
					t.Fatal("refresh mark left before upload")
				}
				// Inspect the new mark before the background worker can clear it.
				s.store.SetSaveCatchUpSink(func(string) {}, s.copyFollowsPeers)
				defer s.store.SetSaveCatchUpSink(s.startSaveCatchUp, s.copyFollowsPeers)
			}
			s.store.SetWriteCommitForTesting(t, true, before, commit, name == "install")
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
			r.SetPathValue("id", doc.ID)
			r.Header.Set("X-Workspace-Key", workspace)
			issueAttachmentRoutesMultipart(t, r, true)
			objects.key = ""
			objects.unbounded = false
			w := httptest.NewRecorder()
			s.createDocumentAttachment(w, r)
			if name == "lost" || name == "busy" {
				if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "" || strings.Contains(w.Body.String(), "not saved") {
					t.Errorf("status=%d header=%v body=%s", w.Code, w.Header(), w.Body)
				}
			}
			if calls != 1 {
				t.Fatalf("attempts=%d status=%d: %s", calls, w.Code, w.Body)
			}
			if name == "install" {
				// SQL confirmed the upload. Only the local copy needs a refresh.
				var saved domain.Attachment
				if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &saved) != nil || saved.URL != "/uploads/"+objects.key {
					t.Fatalf("committed upload status=%d: %s", w.Code, w.Body)
				}
				if !s.store.WorkspaceUnpublished(workspace) {
					t.Error("missing refresh mark after failed install")
				}
			} else if w.Code < 400 || name == "refused" && w.Code != http.StatusForbidden {
				t.Fatalf("status=%d: %s", w.Code, w.Body)
			}
			if err := s.store.ReloadWorkspaceFromSQLForTesting(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
			found := false
			data, _ := s.store.BootstrapFor(workspace)
			for _, d := range data.Documents {
				for _, a := range d.Attachments {
					if d.ID == doc.ID && a.URL == "/uploads/"+objects.key {
						found = true
					}
				}
			}
			keep := name == "lost" || name == "busy" || name == "install"
			if found != keep {
				t.Fatalf("attachment stored=%t", found)
			}
			objects.check(t, objects.key, keep)
		})
	}
}

func TestPreparedUploadCommit(t *testing.T) {
	s, objects := uploadCommitServer(t)
	for _, name := range []string{"lost", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			u := store.FileUpload{ID: secretHash(name), WorkspaceKey: "test-workspace", Purpose: "asset", Filename: "file.txt", ObjectKey: name, ExpectedSize: 4, ExpiresAt: fileUploadNow().Add(time.Hour)}
			if err := s.store.CreateFileUpload(ctx, u, store.FileUploadQuota{}, fileUploadNow()); err != nil {
				t.Fatal(err)
			}
			objects.afterPut = func() {
				if name == "lost" {
					s.store.SetWriteCommitForTesting(t, false, nil, loseUploadReply, false)
				} else {
					cancel()
				}
			}
			w := httptest.NewRecorder()
			s.receiveFileUpload(w, httptest.NewRequestWithContext(ctx, http.MethodPut, "/", strings.NewReader("file")), name, "asset")
			want := http.StatusNoContent
			if name == "lost" {
				want = http.StatusServiceUnavailable
				if w.Header().Get("Retry-After") != "" || !strings.Contains(w.Body.String(), "write_unconfirmed") {
					t.Errorf("unconfirmed upload: %d %s", w.Code, w.Body)
				}
			}
			if w.Code != want {
				t.Errorf("status=%d", w.Code)
			}
			saved, err := s.store.FileUpload(t.Context(), u.ID)
			if err != nil || saved.Status != store.FileUploadCompleted {
				t.Errorf("status=%s err=%v", saved.Status, err)
			}
			objects.check(t, u.ObjectKey, true)
		})
	}
}

func TestExpiredUploadLateCommit(t *testing.T) {
	s, objects := uploadCommitServer(t)
	ctx := t.Context()
	now := fileUploadNow().Add(-time.Hour)
	for i, key := range []string{"first", "late"} {
		u := store.FileUpload{ID: key, WorkspaceKey: "test-workspace", ObjectKey: key, Filename: "file.txt", ExpectedSize: 4, Purpose: "asset", ExpiresAt: now.Add(time.Duration(i+1) * time.Minute)}
		if err := s.store.CreateFileUpload(ctx, u, store.FileUploadQuota{}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := s.store.BeginFileUpload(ctx, key, now); err != nil {
			t.Fatal(err)
		}
		if _, err := objects.Put(ctx, key, strings.NewReader("file"), "text/plain"); err != nil {
			t.Fatal(err)
		}
	}
	finished := false
	objects.beforeDelete = func(key string) {
		if key == "first" {
			if err := s.store.FinishFileUpload(ctx, "late", true, 4, fileUploadNow()); err != nil {
				t.Fatal(err)
			}
			finished = true
		}
	}
	s.cleanupFileUploads(ctx)
	if !finished {
		t.Fatal("cleanup missed first object")
	}
	objects.check(t, "first", false)
	u, err := s.store.FileUpload(ctx, "late")
	if err != nil || u.Status != store.FileUploadCompleted {
		t.Errorf("late upload status=%s: %v", u.Status, err)
	}
	objects.check(t, "late", true)
}

func TestExpiredUploadAttachmentCommit(t *testing.T) {
	s, objects := uploadCommitServer(t)
	doc := uploadCommitDocument(t, s)
	ctx := t.Context()
	data, _ := s.store.BootstrapFor("test-workspace")
	actor := mcpActor{User: data.Viewer, WorkspaceKey: data.Workspace.URLKey}
	now := fileUploadNow()
	u := store.FileUpload{ID: "prepared", WorkspaceKey: actor.WorkspaceKey, UserID: actor.User.ID, ObjectKey: "asset_file.txt", Filename: "file.txt", ExpectedSize: 4, Purpose: "document:" + doc.ID, ExpiresAt: now.Add(time.Minute)}
	if err := s.store.CreateFileUpload(ctx, u, store.FileUploadQuota{}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.BeginFileUpload(ctx, u.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := objects.Put(ctx, u.ObjectKey, strings.NewReader("file"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.FinishFileUpload(ctx, u.ID, true, 4, now); err != nil {
		t.Fatal(err)
	}
	s.store.SetWriteCommitForTesting(t, true, nil, loseUploadReply, false)
	_, err := s.finalizeMCPAttachmentUpload(ctx, actor, data, map[string]any{"document": doc.ID, "assetUrl": "/uploads/" + u.ObjectKey})
	if !errors.Is(err, driver.ErrBadConn) || !errors.Is(err, store.ErrCommitOutcomeUnknown) {
		t.Fatalf("finalize: %v", err)
	}
	clock := fileUploadNow
	defer func() { fileUploadNow = clock }()
	fileUploadNow = func() time.Time { return now.Add(time.Hour) }
	s.cleanupFileUploads(ctx)
	objects.check(t, u.ObjectKey, true)
}

type uploadUnlockFailure struct{}

func (uploadUnlockFailure) WithWorkspaceLock(_ context.Context, _ string, write func() error) error {
	if err := write(); err != nil {
		return err
	}
	return driver.ErrBadConn
}

func TestLogoUploadCommit(t *testing.T) {
	s, objects := uploadCommitServer(t)
	for _, stage := range []string{"owner", "workspace", "unlock"} {
		t.Run(stage, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
			r.SetPathValue("workspaceKey", "test-workspace")
			issueAttachmentRoutesMultipart(t, r, true)
			calls := 0
			objects.afterPut = func() {
				if stage == "unlock" {
					s.store.SetWorkspaceCoordinator(uploadUnlockFailure{})
					t.Cleanup(func() { s.store.SetWorkspaceCoordinator(nil) })
					return
				}
				s.store.SetWriteCommitForTesting(t, false, nil, func(tx *sql.Tx) error {
					calls++
					if stage == "workspace" && calls == 1 {
						return tx.Commit()
					}
					return loseUploadReply(tx)
				}, false)
			}
			w := httptest.NewRecorder()
			s.uploadWorkspaceLogo(w, r)
			if w.Code != http.StatusServiceUnavailable {
				t.Errorf("status=%d: %s", w.Code, w.Body)
			}
			if _, err := s.store.FileUploadByObject(t.Context(), objects.key); err != nil {
				t.Error(err)
			}
			objects.check(t, objects.key, true)
		})
	}
}

func TestUploadCommitLog(t *testing.T) {
	logs := captureServerLogs(t)
	for _, key := range []string{"asset_123.png", "document_attachment_collab_123_abcd_private.txt", "agent_attachment_123_zxc_0_private.txt", "mcp_123_gxy_private.txt"} {
		if uploadCleanupAllowed(t.Context(), "workspace-key", key, errors.Join(store.ErrCommitOutcomeUnknown, errors.New("private title"))) {
			t.Fatal("unexpected cleanup")
		}
		want := key
		if strings.Contains(key, "private") {
			want = store.StoredUploadID(key)
		}
		if !strings.Contains(logs.String(), want) {
			t.Error("missing object identifier")
		}
	}
	if got := logs.String(); strings.Contains(got, "private") || strings.Count(got, "workspace=workspace-key") != 4 {
		t.Fatal("unexpected upload log fields")
	}
}

func TestCodingArtifactUploadCommit(t *testing.T) {
	for _, name := range []string{"cancelled", "put", "lookup", "missing", "refused"} {
		t.Run(name, func(t *testing.T) {
			logs := captureServerLogs(t)
			env := artifactTestEnvForStore(t, selectedFixtureStore(t))
			s := env.server
			storage, err := s.storage()
			if err != nil {
				t.Fatal(err)
			}
			objects := &uploadCommitStorage{Store: storage}
			s.objectStore = objects
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			artifact := domain.CodingArtifact{ID: codingArtifactID("s1", "retry"), SessionID: "s1"}
			objects.afterPut = func() {
				switch name {
				case "cancelled":
					cancel()
				case "refused":
					s.store.SetWriteCommitForTesting(t, false, func() error { return store.ErrAuthForbidden }, nil, false)
				case "put", "lookup":
					// Another request finishes after this one listed the session.
					if err := s.store.AddCodingArtifact(t.Context(), env.workspace, artifact, objects.key); err != nil {
						t.Fatal(err)
					}
					if name == "lookup" {
						if err := s.store.CloseDatabasePoolForTesting(); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			if name == "put" || name == "missing" {
				objects.putErr = io.ErrUnexpectedEOF
			}
			w := env.uploadContext(t, ctx, uploadFields{token: "fcs_session", kind: "screenshot", label: "Before", clientID: "retry", file: testPNG})
			if name == "cancelled" {
				_, key, err := s.store.CodingArtifact(t.Context(), env.workspace, artifact.SessionID, artifact.ID)
				if err != nil || key != objects.key || w.Code != http.StatusCreated {
					t.Errorf("status=%d key=%q err=%v", w.Code, key, err)
				}
			} else if w.Code < 400 {
				t.Errorf("status=%d", w.Code)
			}
			if name == "put" || name == "lookup" {
				if !strings.Contains(logs.String(), objects.key) || !strings.Contains(logs.String(), "workspace="+env.workspace) {
					t.Error("missing retained artifact log")
				}
			}
			objects.check(t, objects.key, name != "missing" && name != "refused")
		})
	}
}

func TestUploadCommitRetryAfter(t *testing.T) {
	for _, cause := range []error{store.ErrDatabaseWriteBusy, driver.ErrBadConn, store.ErrWriteLockBusy, store.ErrMetadataWorkBudget} {
		t.Run(cause.Error(), func(t *testing.T) {
			w := httptest.NewRecorder()
			writeStoreFailure(w, errors.Join(store.ErrCommitOutcomeUnknown, cause), "failure")
			_, err := mcpHandlerResult(w)
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "" || strings.Contains(w.Body.String(), "not saved") || err == nil || strings.Contains(err.Error(), "not saved") {
				t.Errorf("status=%d header=%v body=%s tool=%v", w.Code, w.Header(), w.Body, err)
			}
			w = httptest.NewRecorder()
			status, detail := protocolStoreFailure(w, errors.Join(store.ErrCommitOutcomeUnknown, cause))
			if status != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "" || strings.Contains(detail, "not saved") {
				t.Errorf("protocol status=%d header=%v message=%q", status, w.Header(), detail)
			}
			w = httptest.NewRecorder()
			writeStoreFailure(w, cause, "failure")
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
				t.Error("missing retry delay on refusal")
			}
		})
	}
}

func TestUploadCommitInterruptedReplacement(t *testing.T) {
	storage, err := (&server{uploadPath: t.TempDir()}).storage()
	if err != nil {
		t.Fatal(err)
	}
	const key = "coding-artifact_s1_retry.png"
	if _, err := storage.Put(t.Context(), key, strings.NewReader("original"), "image/png"); err != nil {
		t.Fatal(err)
	}
	short := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(io.ErrUnexpectedEOF))
	if _, err := storage.Put(t.Context(), key, short, "image/png"); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("put: %v", err)
	}
	file, _, _, err := storage.Open(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if b, err := io.ReadAll(file); err != nil || string(b) != "original" {
		t.Fatalf("original bytes=%q err=%v", b, err)
	}
}

func TestUploadCommitCheckpointResponse(t *testing.T) {
	for _, cause := range []error{store.ErrDatabaseWriteBusy, driver.ErrBadConn, context.DeadlineExceeded} {
		w := httptest.NewRecorder()
		writeDocumentCheckpointError(w, errors.Join(store.ErrCommitOutcomeUnknown, cause))
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "" || strings.Contains(w.Body.String(), "not saved") {
			t.Errorf("%v: status=%d header=%v body=%s", cause, w.Code, w.Header(), w.Body)
		}
	}
}

func TestUploadStartRetryAfter(t *testing.T) {
	s, _ := uploadCommitServer(t)
	now := fileUploadNow()
	workspace := s.store.DefaultWorkspaceKey()
	u := store.FileUpload{ID: secretHash("pending"), WorkspaceKey: workspace, Filename: "file.txt", ObjectKey: "pending", Purpose: "asset", ExpectedSize: 4, ExpiresAt: now.Add(time.Hour)}
	if err := s.store.CreateFileUpload(t.Context(), u, store.FileUploadQuota{}, now); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		for _, outcome := range []string{"busy", "unknown"} {
			t.Run(method+"/"+outcome, func(t *testing.T) {
				attempts := 0
				s.store.SetWriteCommitForTesting(t, false, func() error {
					attempts++
					if outcome == "busy" {
						return store.ErrConcurrentWrite
					}
					return nil
				}, func(tx *sql.Tx) error {
					return errors.Join(loseUploadReply(tx), store.ErrConcurrentWrite)
				}, false)
				w := httptest.NewRecorder()
				if method == http.MethodPost {
					r := httptest.NewRequestWithContext(t.Context(), method, "/api/files", strings.NewReader(`{"filename":"file.txt","size":4}`))
					r.Header.Set("Content-Type", "application/json")
					r.Header.Set("X-Workspace-Key", workspace)
					s.createFileUpload(w, r)
				} else {
					s.receiveFileUpload(w, httptest.NewRequestWithContext(t.Context(), method, "/", strings.NewReader("file")), "pending", "asset")
				}
				retry := w.Header().Get("Retry-After")
				if w.Code != http.StatusServiceUnavailable || outcome == "busy" && (attempts < 2 || retry == "") ||
					outcome == "unknown" && (attempts != 1 || retry != "" || !strings.Contains(w.Body.String(), "write_unconfirmed")) {
					t.Fatalf("status=%d attempts=%d retry=%q", w.Code, attempts, retry)
				}
			})
		}
	}
}

func TestAgentAttachmentCopyRollback(t *testing.T) {
	s, objects := uploadCommitServer(t)
	doc := uploadCommitDocument(t, s)
	const original = "agent_attachment_original.txt"
	if _, err := objects.Store.Put(t.Context(), original, strings.NewReader("file"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	s.store.SetWriteCommitForTesting(t, true, func() error { return store.ErrRecordJournalCoverage }, nil, false)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	r.Header.Set("X-Workspace-Key", "test-workspace")
	_, err := s.copyAgentDocumentAttachment(r, doc.ID, original, domain.AgentMessageAttachment{Name: "file.txt"})
	if !errors.Is(err, store.ErrRecordJournalCoverage) || store.MayHaveCommitted(err) {
		t.Fatalf("copy outcome: %v", err)
	}
	objects.check(t, original, true)
	objects.check(t, objects.key, false)
}

func TestSQLiteFailedUploadRelease(t *testing.T) {
	repo, err := store.OpenSQLite(filepath.Join(t.TempDir(), "pending.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	s := &server{store: repo}
	now := fileUploadNow()
	u := store.FileUpload{ID: "pending", WorkspaceKey: "test-workspace", Purpose: "asset", Filename: "file.txt", ObjectKey: "file", ExpectedSize: 4, ExpiresAt: now.Add(time.Hour)}
	ctx, spent := store.WithInteractiveWrite(t.Context(), time.Now().Add(-time.Minute), repo)
	call, sibling := store.WithToolWriteOutcome(ctx), store.WithToolWriteOutcome(ctx)
	if err := repo.CreateFileUpload(call, u, store.FileUploadQuota{}, now); err != nil {
		t.Fatal(err)
	}
	if !store.WriteMayHaveCommitted(call) || store.WriteMayHaveCommitted(sibling) || store.WriteMayHaveCommitted(ctx) {
		t.Fatal("tool commit must belong to its own call")
	}
	if _, err := repo.BeginFileUpload(t.Context(), u.ID, now); err != nil {
		t.Fatal(err)
	}

	spent.NoteQueueWait(time.Now().Add(-time.Minute))
	ctx, cancel := context.WithCancel(ctx)
	cancel()

	// Another transaction briefly holds the writer during cleanup.
	locked, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	repo.SetWriteCommitForTesting(t, false, func() error {
		once.Do(func() { close(locked); <-release })
		return nil
	}, nil, false)
	done := make(chan error, 1)
	other := u
	other.ID, other.ObjectKey = "other", "other"
	go func() { done <- repo.CreateFileUpload(t.Context(), other, store.FileUploadQuota{}, now) }()
	select {
	case <-locked:
	case err := <-done:
		t.Fatalf("writer did not pause: %v", err)
	}
	time.AfterFunc(30*time.Millisecond, func() { close(release) })
	s.releasePendingUpload(ctx, u.ID, now)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if saved, err := repo.FileUpload(t.Context(), u.ID); err != nil || saved.Status != store.FileUploadPending {
		t.Fatalf("upload status %q: %v", saved.Status, err)
	}
	if !store.WriteMayHaveCommitted(ctx) || store.WriteMayHaveCommitted(sibling) {
		t.Fatal("cleanup commit must belong to the request")
	}
}
