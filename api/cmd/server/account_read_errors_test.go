package main

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestAccountEmailRetriesUserRead(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "false")
	for _, repo := range scaleServerTestStores(t) {
		resources := platformDatabaseFixtureScaleTrackResources(t, repo)
		user, _, err := repo.Register(t.Context(), "Email reader", idgen.New("reader-")+"@example.test", idgen.New("password-"))
		if err != nil {
			t.Fatal(err)
		}
		resources.users = append(resources.users, user)
		mailer, sink := newSinkMailer(t)
		s := &server{store: repo, mailer: mailer}
		for name, handler := range map[string]http.HandlerFunc{"verification": s.resendVerification, "reset": s.forgotPassword} {
			t.Run(name, func(t *testing.T) {
				inserts := 0
				ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
					if strings.HasPrefix(q, "INSERT INTO auth_tokens(") {
						inserts++
					}
				})
				var failure, success string
				for _, email := range []string{idgen.New("absent-") + "@example.test", user.Email} {
					request := func(ctx context.Context) *httptest.ResponseRecorder {
						body, _ := json.Marshal(map[string]string{"email": email})
						r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", bytes.NewReader(body))
						r.Header.Set("Content-Type", "application/json")
						w := httptest.NewRecorder()
						handler(w, r)
						return w
					}
					fault := failSettingsRead(ctx, ".authUserByEmail", syscall.ECONNRESET)
					w := request(fault)
					if !fault.fired.Load() || w.Code != 503 || w.Header().Get("Retry-After") == "" || inserts != 0 || len(sink.take()) != 0 || failure != "" && failure != w.Body.String() {
						t.Fatal("expected the same temporary lookup failure for either address")
					}
					failure = w.Body.String()
					w = request(ctx)
					var reply struct {
						Sent bool `json:"sent"`
					}
					if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || !reply.Sent || success != "" && success != w.Body.String() {
						t.Fatal("expected the same acknowledgement for either address")
					}
					success = w.Body.String()
					want := 0
					if email == user.Email {
						want = 1
					}
					if inserts != want || len(sink.take()) != want {
						t.Fatal("unexpected number of requests or messages")
					}
				}
			})
		}
	}
}

func TestProfileRetriesUsernameRead(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		key, user := f.data.Workspace.URLKey, f.data.Viewer
		ctx := context.WithValue(workspaceFixtureContext(t.Context()), authUserContextKey{}, user)
		writes := 0
		ctx = store.WithSQLStatementObserver(ctx, func(q string) {
			if strings.HasPrefix(q, "UPDATE auth_users SET name=") {
				writes++
			}
		})
		update := func(ctx context.Context) int {
			r := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/api/account/profile", strings.NewReader(`{"displayName":"New name","username":"new.handle"}`))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Workspace-Key", key)
			w := httptest.NewRecorder()
			f.service.updateAccountProfile(w, r)
			return w.Code
		}
		if err := repo.WithdrawInstalledWorkspaceForTesting(key); err != nil {
			t.Fatal(err)
		}
		status := update(ctx)
		if err := repo.ReloadWorkspaceFromSQLForTesting(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		if status != 503 || writes != 0 {
			t.Fatalf("refused profile read returned %d with %d writes", status, writes)
		}
		if got, err := repo.UserByID(t.Context(), user.ID); err != nil || got.DisplayName != user.DisplayName {
			t.Fatal("profile changed before retry", err)
		}
		if status := update(ctx); status != 200 || writes != 1 {
			t.Fatalf("retry returned %d with %d writes", status, writes)
		}
		saved, ok := repo.WorkspaceMetadataFields(key, "userSettings")
		if got, err := repo.UserByID(t.Context(), user.ID); err != nil || got.DisplayName != "New name" || !ok || saved.UserSettings[user.ID].Username != "new.handle" {
			t.Fatal("expected both profile changes", err)
		}
	}
}

func TestMigrationPreviewRetriesDirectoryRead(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		key := f.data.Workspace.URLKey
		ctx := context.WithValue(workspaceFixtureContext(t.Context()), authUserContextKey{}, f.data.Viewer)
		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/migrations/preview", f.service.previewMigration)
		handler := f.service.withHTTPCreateReceipts(mux, mux)
		preview := func(ctx context.Context) int {
			t.Helper()
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			part, err := form.CreateFormFile("file", "bundle.json")
			if err != nil {
				t.Fatal(err)
			}
			if err := json.NewEncoder(part).Encode(domain.MigrationBundle{Workspace: f.data.Workspace, Teams: f.data.Teams[:1]}); err != nil {
				t.Fatal(err)
			}
			if err := form.Close(); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/migrations/preview", &body)
			r.Header.Set("X-Workspace-Key", key)
			r.Header.Set("Content-Type", form.FormDataContentType())
			w := httptest.NewRecorder()
			r.Header.Set("Idempotency-Key", "preview")
			handler.ServeHTTP(w, r)
			return w.Code
		}
		jobs := func() []domain.MigrationJob {
			data, ok := repo.WorkspaceMetadataFields(key, "migrationJobs")
			if !ok {
				t.Fatal("missing workspace")
			}
			return data.MigrationJobs
		}
		fault := refuseQuery(ctx, ".SelectedMembers")
		if status := preview(fault); status != 503 || !fault.fired.Load() || len(jobs()) != 0 {
			t.Fatalf("refused preview returned %d with %d jobs, fault fired=%t", status, len(jobs()), fault.fired.Load())
		}
		if status := preview(ctx); status != 201 {
			t.Fatalf("preview retry returned %d", status)
		}
		saved := jobs()
		if len(saved) != 1 || saved[0].UserID != f.data.Viewer.ID || len(saved[0].Mappings) != 1 || saved[0].Mappings[0].TargetID != f.data.Teams[0].ID {
			t.Fatal("expected a single mapped preview")
		}
	}
}

func TestEmailIntakeRetriesWorkspaceRead(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		key := f.data.Workspace.URLKey
		ctx := workspaceFixtureContext(t.Context())
		if err := repo.MutateWorkspace(ctx, key, "test.intake", "", nil, func(data *domain.Bootstrap) error {
			data.EmailIntakeAddresses = []domain.EmailIntakeAddress{{ID: key, TeamID: f.data.Teams[0].ID, Enabled: true, VerificationState: "verified", InboundTokenHash: secretHash(key)}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		receive := func() *httptest.ResponseRecorder {
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/email-intake/"+key+"/receive", strings.NewReader(`{"messageId":"one","subject":"A request"}`))
			r.SetPathValue("token", key)
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			f.service.receiveEmailIntake(w, r)
			return w
		}
		if err := repo.WithdrawInstalledWorkspaceForTesting(key); err != nil {
			t.Fatal(err)
		}
		w := receive()
		if err := repo.ReloadWorkspaceFromSQLForTesting(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		if w.Code != 503 || w.Header().Get("Retry-After") == "" {
			t.Fatalf("refused intake returned %d", w.Code)
		}
		var first domain.Issue
		for _, want := range []int{201, 200} {
			w = receive()
			var issue domain.Issue
			if w.Code != want || json.Unmarshal(w.Body.Bytes(), &issue) != nil || issue.ID == "" || first.ID != "" && issue.ID != first.ID {
				t.Fatalf("intake returned %d, expected one issue", w.Code)
			}
			first = issue
		}
	}
}
