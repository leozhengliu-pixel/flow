package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// A sync window recovers its summary from SQL if the installed generation
// moves ahead. A policy change during that read still blocks delivery.
func TestSyncReadRetriesChangedAccessMetadata(t *testing.T) {
	scaleOptions(t)
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			prefix := idgen.New("sw575-")
			open := prefix + "open"
			public := f.data.Teams[0].ID
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw575_seed", "", nil, func(data *domain.Bootstrap) error {
				data.Projects = []domain.Project{
					{ID: open, Name: "Open", TeamIDs: []string{public}, Status: data.ProjectStatuses[0]},
					{ID: prefix + "other", Name: "Other", TeamIDs: []string{public}, Status: data.ProjectStatuses[0]},
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			// The forced change mirrors the production writer (a key's
			// last-used time): it advances the workspace metadata revision
			// without advancing the authorization epoch, so the read must
			// answer it instead of revoking the viewer's access. A project
			// update header is not policy-bearing and reaches the window as
			// the project's latest update time.
			base := time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)
			minute := 0
			change := func(label string) time.Time {
				minute++
				at := base.Add(time.Duration(minute) * time.Minute)
				if err := repo.MutateWorkspace(workspaceFixtureContext(context.Background()), workspace, "scale_p21.sw575_update", "", nil, func(data *domain.Bootstrap) error {
					if data.ProjectUpdates == nil {
						data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
					}
					data.ProjectUpdates[open] = []domain.ProjectUpdate{{ID: prefix + label, ProjectID: open, CreatedAt: at, Health: "onTrack", User: data.Viewer}}
					return nil
				}); err != nil {
					t.Error(err)
				}
				return at
			}
			read := func(ctx context.Context, client *http.Client, token string) *httptest.ResponseRecorder {
				r := httptest.NewRequestWithContext(ctx, http.MethodGet, scalePath("projects", scaleProjectQuery(), "", 100), nil)
				r.Header.Set("X-Workspace-Key", workspace)
				r.Header.Set("X-Request-ID", "scale-p21-sw575")
				if token != "" {
					r.Header.Set("Authorization", "Bearer "+token)
				}
				if client != nil {
					origin, _ := url.Parse(f.host.URL)
					for _, cookie := range client.Jar.Cookies(origin) {
						r.AddCookie(cookie)
					}
				}
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r)
				return w
			}
			// The flaky CI reads used a team-selected key, whose first use
			// writes its last-used time in the background. Settle that write
			// (later uses within the minute write nothing) so the forced
			// changes below are the only ones.
			selected := scaleKey(t, f, []string{"read"}, []string{public})
			if w := read(t.Context(), nil, selected); w.Code != http.StatusOK {
				t.Fatalf("warm read %d %.300s", w.Code, w.Body.String())
			}
			settleKeyUse(t, repo, workspace, selected)

			for _, principal := range []struct {
				name   string
				client *http.Client
				token  string
			}{{"admin", f.admin, ""}, {"key-selected", nil, selected}} {
				t.Run(principal.name, func(t *testing.T) {
					at := change(principal.name + "-before")
					quiet := read(t.Context(), principal.client, principal.token)
					calls := 0
					ctx := store.WithAccessChangedReadHookForTesting(t.Context(), func(attempt int) {
						calls++
						change(fmt.Sprintf("%s-after-%d", principal.name, attempt))
					})
					w := read(ctx, principal.client, principal.token)
					if w.Code != http.StatusOK || calls != 1 {
						t.Fatalf("content write interrupted the window: status=%d attempts=%d", w.Code, calls)
					}
					var page struct {
						Items         []domain.Project     `json:"items"`
						LatestUpdates map[string]time.Time `json:"latestUpdates"`
					}
					if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
						t.Fatal(err)
					}
					if !slices.ContainsFunc(page.Items, func(project domain.Project) bool { return project.ID == open }) || !page.LatestUpdates[open].Equal(at) {
						t.Fatalf("window did not keep the selected update %s", at)
					}
					if quiet.Code != http.StatusOK || !bytes.Equal(quiet.Body.Bytes(), w.Body.Bytes()) {
						t.Fatal("recovered window differs from its original snapshot")
					}
				})
			}
			member, user := resourceAccessScaleJoin(t, f, "Window member", prefix+"@example.test", "member", public)
			calls := 0
			ctx := store.WithAccessChangedReadHookForTesting(t.Context(), func(int) {
				calls++
				if calls == 1 {
					if err := repo.SuspendMember(t.Context(), f.data.Workspace.ID, user.ID); err != nil {
						t.Fatal(err)
					}
				}
			})
			if w := read(ctx, member, ""); w.Code != http.StatusForbidden || calls != 1 || bytes.Contains(w.Body.Bytes(), []byte(open)) {
				t.Fatalf("changed window policy was accepted: status=%d attempts=%d", w.Code, calls)
			}
		})
	}
}

func settleKeyUse(t *testing.T, repo *store.SQLiteStore, workspace, secret string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	hash := secretHash(secret)
	for {
		data, ok := repo.BootstrapForContext(ctx, workspace)
		if ok && slices.ContainsFunc(data.APIKeys, func(key domain.APIKey) bool { return key.SecretHash == hash && key.LastUsedAt != nil }) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("key use did not settle", ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
}
