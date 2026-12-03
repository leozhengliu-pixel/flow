package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestScalePointAuthorizationBudget(t *testing.T) {
	documentReadAuthorityEnv(t)
	defer completeDocumentAuthorizationReads.Store(false)
	defer completeIssueWriteReads.Store(false)
	database := newScaleDatabase(t)
	repo, workspace := database.repo, database.key
	viewer := database.users[0]
	_, token, err := repo.Login(t.Context(), viewer.Email, scalePassword)
	if err != nil {
		t.Fatal(err)
	}
	const docID, issueID, projectID = "auth-budget-document", "auth-budget-issue", "auth-budget-project"
	var team domain.Team
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "point_authorization.budget_seed", "", nil, func(data *domain.Bootstrap) error {
		team = data.Teams[0]
		data.Documents = append(data.Documents, domain.Document{ID: docID, Title: "Budget document", Creator: viewer, TeamIDs: []string{team.ID}})
		data.Issues = append(data.Issues, domain.Issue{ID: issueID, Identifier: "BUD-286", Title: "Budget issue", Creator: viewer, Team: team})
		data.Projects = []domain.Project{{ID: projectID, Name: "Budget project", TeamIDs: []string{team.ID}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := repo.BoundedMetadataViewForTesting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	counts := store.CountMetadataReadsForTesting()
	service := &server{store: view}
	requests := []struct{ name, method, path, body string }{
		{"document PATCH", http.MethodPatch, "/api/documents/" + docID, `{"content":"Saved text","contentData":{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Saved text"}]}]}}`},
		{"comments GET", http.MethodGet, "/api/documents/" + docID + "/comments", ""},
		{"issue PATCH", http.MethodPatch, "/api/issue-records/" + issueID, `{"estimate":3}`},
		{"issue PATCH by identifier", http.MethodPatch, "/api/issue-records/BUD-286", `{"estimate":3}`},
		{"document project link", http.MethodPatch, "/api/documents/" + docID, `{"projectIds":["` + projectID + `"]}`},
		{"issue project link", http.MethodPatch, "/api/issue-records/" + issueID, `{"projectId":"` + projectID + `"}`},
	}
	type cost struct {
		statements      int
		decoded         int64
		elapsed         time.Duration
		projectionCalls int
	}
	measure := func(old bool) []cost {
		completeDocumentAuthorizationReads.Store(old)
		completeIssueWriteReads.Store(old)
		costs := make([]cost, len(requests))
		for index, req := range requests {
			var elapsed [5]time.Duration
			for sample := range elapsed {
				view.ForgetResidentImageForTesting(workspace)
				r := httptest.NewRequest(req.method, req.path, bytes.NewBufferString(req.body))
				r.Header.Set("X-Workspace-Key", workspace)
				r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
				var sampleCost cost
				r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) {
					sampleCost.statements++
					var pcs [80]uintptr
					frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
					for {
						frame, more := frames.Next()
						if strings.HasSuffix(frame.Function, ".projectBootstrapForUser") {
							sampleCost.projectionCalls++
							break
						}
						if !more {
							break
						}
					}
				}))
				w := httptest.NewRecorder()
				r, closeReads := beginRequestResourceReads(r)
				before, start := counts(), time.Now()
				service.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					elapsed[sample] = time.Since(start)
					if req.name == "issue PATCH by identifier" && r.URL.Path != "/api/issue-records/"+issueID {
						t.Errorf("issue identifier reached the handler without resolving to %s", issueID)
					}
					w.WriteHeader(http.StatusNoContent)
				})).ServeHTTP(w, r)
				sampleCost.decoded = counts().DecodedBytes - before.DecodedBytes
				closeReads()
				if w.Code != http.StatusNoContent || view.MetadataWorkUsedForTesting() != 0 {
					t.Fatalf("%s returned %d or retained work: %.200s", req.name, w.Code, w.Body)
				}
				if !old && sampleCost.projectionCalls != 0 {
					t.Fatalf("%s called projectBootstrapForUser", req.name)
				}
				if !old && (sampleCost.statements > 25 || sampleCost.decoded <= 0 || sampleCost.decoded > 8<<10) {
					t.Fatalf("%s exceeded the point read budget: %+v", req.name, sampleCost)
				}
				costs[index] = sampleCost
			}
			slices.Sort(elapsed[:])
			costs[index].elapsed = elapsed[len(elapsed)/2]
		}
		return costs
	}
	small := measure(false)
	seedPointAuthorizationBudget(t, database, team)
	if err := view.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
		t.Fatal(err)
	}
	large, baseline := measure(false), measure(true)
	for index, req := range requests {
		t.Logf("%s: small %d SQL, %d decoded bytes; large %d SQL, %d decoded bytes, median %s (previous %s)",
			req.name, small[index].statements, small[index].decoded, large[index].statements, large[index].decoded, large[index].elapsed.Round(time.Microsecond), baseline[index].elapsed.Round(time.Microsecond))
		if large[index].statements != small[index].statements || large[index].decoded != small[index].decoded {
			t.Errorf("%s grew with workspace size: small=%+v large=%+v", req.name, small[index], large[index])
		}
		if index < 4 && large[index].elapsed > 50*time.Millisecond {
			t.Errorf("%s authorization median %s exceeds the 50 ms budget", req.name, large[index].elapsed)
		}
	}
	if baseline[0].projectionCalls == 0 || baseline[1].projectionCalls == 0 {
		t.Fatal("baseline did not exercise the document projection")
	}
}

func seedPointAuthorizationBudget(t *testing.T, database *scaleDatabase, team domain.Team) {
	t.Helper()
	rows := database.query(t, `SELECT COUNT(*) FROM workspace_memberships WHERE workspace_id=?`, database.workspaceID)
	var existing int
	if !rows.Next() || rows.Scan(&existing) != nil || rows.Close() != nil {
		t.Fatal("read membership count")
	}
	if existing >= 300 {
		t.Fatal("budget fixture already has 300 users")
	}
	db := scaleDB{DB: database.reader, driver: database.config.Driver}
	users := scaleInserter{t: t, db: db, prefix: `INSERT INTO auth_users(id,email,name,display_name,avatar_url,password_hash,email_verified_at,active,created_at,updated_at)`, columns: 10}
	members := scaleInserter{t: t, db: db, prefix: `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at)`, columns: 5}
	teams := scaleInserter{t: t, db: db, prefix: `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at)`, columns: 5}
	prefix := idgen.New("auth-budget-user-")
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	for n := existing; n < 300; n++ {
		id := fmt.Sprintf("%s-%03d", prefix, n)
		users.add(id, id+"@example.test", "Budget member", "Budget member", "", "", stamp, 1, stamp, stamp)
		members.add(database.workspaceID, id, "member", "active", stamp)
		teams.add(database.workspaceID, team.ID, id, "member", stamp)
	}
	users.flush()
	members.flush()
	teams.flush()
	t.Cleanup(func() {
		if _, err := db.Exec(`DELETE FROM auth_users WHERE id LIKE ?`, prefix+"-%"); err != nil {
			t.Errorf("remove budget accounts: %v", err)
		}
	})
	if err := database.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), database.key, "point_authorization.budget_grow", "", nil, func(data *domain.Bootstrap) error {
		for n := len(data.Teams); n < 20; n++ {
			id, key := fmt.Sprintf("%s-team-%02d", prefix, n), fmt.Sprintf("B%02d", n)
			data.Teams = append(data.Teams, domain.Team{ID: id, Key: key, Name: "Budget team"})
		}
		for n := len(data.Projects); n < 2000; n++ {
			id := fmt.Sprintf("auth-budget-project-%04d", n)
			data.Projects = append(data.Projects, domain.Project{ID: id, Name: id, TeamIDs: []string{team.ID}, Description: strings.Repeat("Unrelated project description. ", 32)})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
