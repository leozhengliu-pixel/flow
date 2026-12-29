package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestScaleListMemberActivity(t *testing.T) {
	scaleOptions(t)
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			_, person := resourceAccessScaleJoin(t, f, "List member", idgen.New("list-")+"@example.test", "member", f.data.Teams[0].ID)
			read := func(path string, dst any) {
				t.Helper()
				w := resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, path, workspace)
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), dst) != nil {
					t.Fatalf("invalid response for %s, status %d", path, w.Code)
				}
			}
			check := func(path string, users []domain.User, active bool) {
				t.Helper()
				index := slices.IndexFunc(users, func(u domain.User) bool { return u.ID == person.ID })
				if index < 0 || users[index].DisplayName != person.DisplayName || users[index].Active != active {
					t.Errorf("%s should retain the member with active=%t", path, active)
				}
			}
			var previousEpoch string
			checkLists := func(active bool) {
				t.Helper()
				var epoch string
				for _, surface := range []string{"projects-page", "initiatives-page"} {
					var manifest struct {
						AuthzEpoch string
						Core       struct {
							Users   []domain.User
							Members []domain.WorkspaceMember
						}
					}
					read("/api/sync/manifest?surface="+surface, &manifest)
					if manifest.AuthzEpoch == "" || manifest.AuthzEpoch == previousEpoch || len(manifest.Core.Members) != 0 {
						t.Fatalf("%s should have a fresh epoch and omit memberships", surface)
					}
					epoch = manifest.AuthzEpoch
					check(surface, manifest.Core.Users, active)
				}
				previousEpoch = epoch
				for _, path := range []string{"/api/resource-windows/members?collection=users&limit=50", "/api/sync/records?surface=resource-window&kind=users&limit=100"} {
					var page store.RecordPage
					read(path, &page)
					if page.AuthzEpoch != epoch || page.HasMore {
						t.Fatalf("%s should return one page at the manifest epoch", path)
					}
					users := make([]domain.User, len(page.Items))
					for i, item := range page.Items {
						if err := json.Unmarshal(item.Data, &users[i]); err != nil {
							t.Fatal(err)
						}
					}
					check(path, users, active)
				}
				var legacy struct{ Users []domain.User }
				read("/api/issue-records/bootstrap?projection=project-list", &legacy)
				check("project-list", legacy.Users, active)
				var account domain.User
				read("/api/users/"+person.ID, &account)
				check("public user", []domain.User{account}, true)
			}
			checkLists(true)
			for _, action := range []string{"suspend", "resume"} {
				authRequest[map[string]any](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+workspace+"/members/"+person.ID+"/"+action, nil, "", http.StatusNoContent)
				checkLists(action == "resume")
			}
		})
	}
}
