package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// The authorization harness checks policy controls and response stability
// after reopening the serving store for every principal and credential.

type harnessPrincipal struct {
	name string
	user domain.User
}

type harnessRow struct {
	name, method, pattern, path, body string
}

type harnessControl struct {
	key     string
	allowed bool
}

type harnessCredential struct {
	name string
	key  *domain.APIKey
}

type harnessFixture struct {
	f                                                 notificationsFixture
	repo                                              *store.SQLiteStore
	foreign                                           scalePlatformFixture
	workspace, prefix, public, privateTeam, childTeam string
	publicKey                                         string
	archived                                          time.Time
	ids                                               map[string]string
	principals                                        []harnessPrincipal
	tokens                                            map[string]string
	credentials                                       []harnessCredential
}

// Both handlers share the store. The last installed sink starts immediate
// webhook attempts even with the periodic delivery scheduler stopped.
func (fx *harnessFixture) backgroundIdle() bool {
	for _, service := range []*server{fx.f.service, fx.foreign.service} {
		background := service.backgroundWork()
		background.mu.Lock()
		busy := background.running != 0
		background.mu.Unlock()
		if busy {
			return false
		}
	}
	return true
}

func (fx *harnessFixture) waitForWrites(t *testing.T) {
	t.Helper()
	streamWait(t, "fixture background writes", fx.backgroundIdle)
	if err := fx.repo.DrainCredentialActivity(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestHarnessWaitsForWebhookWrite(t *testing.T) {
	fx := harnessSetup(t, nil)
	// Hold the immediate delivery just before it records the attempt.
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	hold := sync.OnceFunc(func() {
		close(entered)
		<-release
	})
	background := fx.foreign.service.backgroundWork()
	background.ctx = store.WithSQLStatementObserver(background.ctx, func(query string) {
		if strings.HasPrefix(query, "UPDATE webhook_deliveries SET status=?,attempt=?") {
			hold()
		}
	})
	authRequest[domain.Issue](t, fx.f.admin, http.MethodPost, fx.f.host.URL+"/api/issue-records", map[string]any{"title": "Webhook write", "teamId": fx.public}, fx.workspace, http.StatusCreated)
	waitForShutdownPhase(t, entered, "webhook attempt")
	if fx.backgroundIdle() {
		t.Fatal("fixture ready for a direct write while delivery is pending")
	}
	resume()
	fx.waitForWrites(t)
	page, err := fx.repo.WebhookDeliveries(t.Context(), store.WebhookDeliveryQuery{Workspace: fx.workspace, WebhookID: "m2-hook"})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Items {
		if item.EventType == "Issue" && item.Attempt == 1 {
			return
		}
	}
	t.Fatal("fixture ready before the issue delivery was recorded")
}

func harnessSetup(t *testing.T, seed func(*harnessFixture, *domain.Bootstrap)) *harnessFixture {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo, err := store.OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	f := notificationsSetupWithStore(t, config, repo)
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	fx := &harnessFixture{f: f, repo: f.repository, workspace: f.data.Workspace.URLKey, prefix: idgen.New("sw491-"), public: f.public}
	fx.foreign = resourceAccessScaleFixture(t, fx.repo)
	if err := fx.foreign.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), fx.repo, fx.foreign.data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	data, found := fx.repo.WorkspaceMetadata(fx.workspace)
	if !found {
		t.Fatal("M workspace missing")
	}
	for _, project := range data.Projects {
		if project.ID == "m2-unrelated" && len(project.TeamIDs) == 1 {
			fx.privateTeam = project.TeamIDs[0]
		}
	}
	for id, settings := range data.TeamSettings {
		if settings.ParentTeamID == fx.privateTeam && fx.privateTeam != "" {
			fx.childTeam = id
		}
	}
	if fx.privateTeam == "" || fx.childTeam == "" {
		t.Fatal("M private/child team missing")
	}
	prefix := fx.prefix
	fx.publicKey = prefix + "PUB"
	fx.ids = map[string]string{
		"pub-project": prefix + "pub-project", "child-project": prefix + "child-project", "unscoped-project": prefix + "unscoped-project",
		"archived-project": prefix + "archived-project", "pub-initiative": prefix + "pub-initiative", "private-initiative": prefix + "private-initiative",
		"unscoped-initiative": prefix + "unscoped-initiative", "retired-team": prefix + "retired-team", "archived-team": prefix + "archived-team",
	}
	fx.archived = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	archived := fx.archived
	ids := fx.ids
	fx.waitForWrites(t)
	if err := fx.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), fx.workspace, "scale_p21.sw491_seed", "", nil, func(data *domain.Bootstrap) error {
		for index := range data.Teams {
			if data.Teams[index].ID == f.public {
				data.Teams[index].Key = fx.publicKey
			}
		}
		data.Teams = append(data.Teams,
			domain.Team{ID: ids["retired-team"], Key: ids["retired-team"], RetiredAt: &archived},
			domain.Team{ID: ids["archived-team"], Key: ids["archived-team"], ArchivedAt: &archived},
		)
		data.Projects = append(data.Projects,
			domain.Project{ID: ids["pub-project"], SlugID: prefix + "pub-current", PreviousSlugIDs: []string{prefix + "pub-old"}, TeamIDs: []string{f.public}},
			domain.Project{ID: ids["child-project"], TeamIDs: []string{fx.childTeam}},
			domain.Project{ID: ids["unscoped-project"], TeamIDs: []string{}},
			domain.Project{ID: ids["archived-project"], TeamIDs: []string{f.public}, ArchivedAt: &archived},
		)
		data.Initiatives = append(data.Initiatives,
			domain.Initiative{ID: ids["pub-initiative"], SlugID: prefix + "init-current", PreviousSlugIDs: []string{prefix + "init-old"}, ProjectIDs: []string{ids["pub-project"]}, ContributingTeamIDs: []string{f.public}},
			domain.Initiative{ID: ids["private-initiative"], LeadTeamID: fx.privateTeam},
			domain.Initiative{ID: ids["unscoped-initiative"], ProjectIDs: []string{}, ContributingTeamIDs: []string{}},
		)
		data.ProjectRelations = append(data.ProjectRelations,
			domain.ProjectRelation{ID: prefix + "prel-private", ProjectID: ids["pub-project"], RelatedProjectID: "m2-unrelated", Type: "blocks"},
			domain.ProjectRelation{ID: prefix + "prel-public", ProjectID: ids["pub-project"], RelatedProjectID: ids["unscoped-project"], Type: "blocks"},
		)
		data.InitiativeRelations = append(data.InitiativeRelations,
			domain.InitiativeRelation{ID: prefix + "irel-private", InitiativeID: ids["pub-initiative"], RelatedInitiativeID: ids["private-initiative"], Type: "blocks"},
			domain.InitiativeRelation{ID: prefix + "irel-public", InitiativeID: ids["pub-initiative"], RelatedInitiativeID: ids["unscoped-initiative"], Type: "blocks"},
		)
		data.Reviews = append(data.Reviews,
			domain.CodeReview{ID: prefix + "review-open", SlugID: prefix + "review-open-slug", Provider: "github", Title: "open"},
			domain.CodeReview{ID: prefix + "review-hidden", SlugID: prefix + "review-hidden-slug", Provider: "github", Title: "hidden", IssueIDs: []string{prefix + "missing-issue"}},
		)
		data.Trash = append(data.Trash, domain.TrashEntry{ID: prefix + "trash", ResourceType: "project", ResourceID: prefix + "trashed-project", Title: "trashed", Payload: json.RawMessage(`{}`), DeletedAt: archived, ExpiresAt: archived.AddDate(1, 0, 0)})
		if seed != nil {
			seed(fx, data)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.reader.key = fx.workspace
	for _, item := range f.principals {
		fx.principals = append(fx.principals, harnessPrincipal{item.name, item.user})
	}
	_, suspended := resourceAccessScaleJoin(t, f.scalePlatformFixture, "sw491-suspended", idgen.New("sw491-user-")+"@example.test", "member", f.public)
	fx.principals = append(fx.principals, harnessPrincipal{"suspended", suspended}, harnessPrincipal{"outsider", fx.foreign.data.Viewer})
	fx.waitForWrites(t)
	if err := fx.repo.SuspendMember(t.Context(), f.data.Workspace.ID, suspended.ID); err != nil {
		t.Fatal(err)
	}
	fx.waitForWrites(t)
	fx.tokens = map[string]string{}
	for _, item := range fx.principals {
		_, token, err := fx.repo.Login(t.Context(), item.user.Email, "p03-fixture-password")
		if err != nil {
			t.Fatal(item.name, err)
		}
		fx.tokens[item.user.ID] = token
	}
	fx.credentials = []harnessCredential{
		{"session", nil},
		{"unrestricted", &domain.APIKey{ID: "m2-key", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "all"}},
		{"selected-empty", &domain.APIKey{ID: "m2-key", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "selected", TeamIDs: []string{}}},
		{"selected-set", &domain.APIKey{ID: "m2-key", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "selected", TeamIDs: []string{f.public}}},
	}
	return fx
}

func (fx *harnessFixture) run(t *testing.T, label string, rows []harnessRow, controls []harnessControl) {
	t.Helper()
	fx.runPart(t, label, rows, controls, 0, 1)
}

// runPart runs the rows whose index is part modulo parts, so a long table
// runs in several top-level tests that the CI shards spread. A row keeps its
// index in the whole table, and only the
// controls of the selected rows apply.
func (fx *harnessFixture) runPart(t *testing.T, label string, rows []harnessRow, controls []harnessControl, part, parts int) {
	t.Helper()
	selected, count := map[string]bool{}, 0
	for index, item := range rows {
		if index%parts == part {
			selected[item.name] = true
			count++
		}
	}
	if parts > 1 {
		label = fmt.Sprintf("%s part %d/%d", label, part+1, parts)
	}
	type outcome struct {
		Allowed  bool
		Resource bool
		Status   int
		Body     string
		Header   http.Header
		Pattern  string
	}
	f, repo, workspace := fx.f, fx.repo, fx.workspace
	workspaceID := f.data.Workspace.ID
	beforeRows := f.issueRowsHash(t)
	reopened, err := store.OpenDatabaseContext(t.Context(), f.reader.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	// Startup may backfill project progress before either replica serves
	// the requests in this table.
	afterOpen, err := reopened.RecordJournalHead(t.Context(), workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registered := map[string]bool{}
	for _, item := range rows {
		if registered[item.pattern] {
			continue
		}
		registered[item.pattern] = true
		pattern := item.pattern
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			values := map[string]string{}
			for _, name := range []string{"id", "type", "relationId", "commentId", "milestoneId", "workspaceKey", "teamId", "userId", "stateId", "templateId", "sectionId", "resourceId", "noteId", "attachmentId"} {
				if value := r.PathValue(name); value != "" {
					values[name] = value
				}
			}
			w.Header().Set("X-SW491-Leaf", pattern)
			writeJSON(w, http.StatusOK, values)
		})
	}
	cells, successes, refusals := 0, 0, 0
	allowedBy := map[string]bool{}
	for index, item := range rows {
		if index%parts != part {
			continue
		}
		t.Run(item.name, func(t *testing.T) {
			warm := map[string]outcome{}
			for _, phase := range []struct {
				name   string
				source *store.SQLiteStore
			}{
				{"warm", repo}, {"reopened", reopened},
			} {
				t.Run(phase.name, func(t *testing.T) {
					source := phase.source
					service := &server{store: source}
					for _, who := range fx.principals {
						for _, credential := range fx.credentials {
							key := who.name + "/" + credential.name
							t.Run(key, func(t *testing.T) {
								build := func() (*http.Request, func(), *projectionHold) {
									request := f.literalRequest(who.user, credential.key, nil)
									parsed, err := url.Parse(item.path)
									if err != nil {
										t.Fatal(err)
									}
									request.URL, request.Method = parsed, item.method
									request.Body = http.NoBody
									if item.body != "" {
										request.Body = io.NopCloser(strings.NewReader(item.body))
										request.ContentLength = int64(len(item.body))
									}
									request.SetPathValue("workspaceKey", "")
									request.SetPathValue("workspace", "")
									request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: fx.tokens[who.user.ID]})
									hold := &projectionHold{gate: newMetadataReadGate(64, 64, time.Minute, 0)}
									request = request.WithContext(context.WithValue(request.Context(), projectionHoldKey{}, hold))
									request, release := beginRequestResourceReads(request)
									return request, release, hold
								}
								// The bare decision with the wrapper's explicit arguments.
								bare, releaseBare, bareHold := build()
								resource := service.resourceAllowed(bare, workspace, who.user.ID)
								releaseBare()
								if bareHold.held {
									<-bareHold.gate.slots
									t.Fatal("authorization decision took a whole-workspace projection slot")
								}
								request, release, hold := build()
								defer release()
								recorder := httptest.NewRecorder()
								allowed := service.authorizeWorkspaceRequest(recorder, request, who.user)
								pattern := ""
								if allowed {
									_, pattern = mux.Handler(request)
									mux.ServeHTTP(recorder, request)
								}
								if hold.held {
									<-hold.gate.slots
									t.Fatal("authorization middleware took a whole-workspace projection slot")
								}
								got := outcome{allowed, resource, recorder.Code, recorder.Body.String(), recorder.Header().Clone(), pattern}
								bodyRefusal := !allowed && recorder.Code == http.StatusBadRequest && authorizationBodyError(request) != nil
								if bodyRefusal {
									assertInvalidAuthorizationBody(t, recorder.Body.Bytes())
								}
								if allowed && (recorder.Code != http.StatusOK && recorder.Code != http.StatusNotFound || recorder.Code == http.StatusOK && pattern != item.pattern) || !allowed && !bodyRefusal && recorder.Code != http.StatusForbidden && recorder.Code != http.StatusNotFound {
									t.Fatalf("unexpected middleware result %+v", got)
								}
								if phase.name == "warm" {
									warm[key] = got
								} else if want := warm[key]; !reflect.DeepEqual(want, got) {
									t.Fatalf("authorization after reopen = %+v, want %+v", got, want)
								}
								cells++
								if allowed {
									successes++
									allowedBy[item.name+"/"+key] = true
								} else {
									refusals++
								}
								if request.Context().Value(pagedMetadataHandoffKey{}) != nil {
									t.Fatal("authorization created a complete paged handoff")
								}
							})
						}
					}
				})
			}
		})
	}
	// Assert the fixture's independent allow and deny controls in both phases.
	for _, required := range controls {
		if !selected[strings.SplitN(required.key, "/", 2)[0]] {
			continue
		}
		if allowedBy[required.key] != required.allowed {
			t.Error("independent policy control failed", required.key, required.allowed)
		}
	}
	if want := count * 2 * len(fx.principals) * len(fx.credentials); cells != want || successes == 0 || refusals == 0 {
		t.Fatal(label+" table lost cells", cells, want, successes, refusals)
	}
	for _, source := range []*store.SQLiteStore{repo, reopened} {
		if source.MetadataWorkUsedForTesting() != 0 || source.WorkspaceMetadataDecodes() != 0 {
			t.Fatal("authorization leaked work or decoded complete metadata")
		}
	}
	if after := f.issueRowsHash(t); after != beforeRows {
		t.Fatal("authorization changed persisted issue rows")
	}
	if after, err := repo.RecordJournalHead(t.Context(), workspaceID); err != nil || after != afterOpen {
		t.Fatalf("authorization moved journal head from %q to %q: %v", afterOpen, after, err)
	}
	t.Logf("%s authorization cells=%d success/refusal=%d/%d", label, cells, successes, refusals)
}
