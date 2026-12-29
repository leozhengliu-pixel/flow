package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Reference for project bodies naming only people and the public team.
func projectPeopleIndividually(s *server, r *http.Request, a store.AccessContext, input domain.ProjectMutationInput) (bool, error) {
	ids := input.MemberIDs
	if input.LeadID != nil {
		ids = append([]string{*input.LeadID}, ids...)
	}
	for _, id := range ids {
		members, err := s.store.ListMembers(r.Context(), a.WorkspaceID)
		if err != nil {
			return false, err
		}
		found := slices.ContainsFunc(members, func(m domain.WorkspaceMember) bool { return m.User.ID == id })
		if found && a.ViewerRole() == "guest" && id != authUser(r).ID {
			teams, err := s.store.ListTeamMembers(r.Context(), a.WorkspaceID)
			if err != nil {
				return false, err
			}
			found = slices.ContainsFunc(teams, func(m domain.TeamMember) bool { return m.UserID == id && a.TeamRowVisible(m.TeamID) })
		}
		if !found {
			if ok, err := s.formerMemberOutsideWrite(r.Context(), workspaceKey(r), id); err != nil || !ok {
				return false, err
			}
		}
	}
	return true, nil
}

func TestProjectPeopleAuthorizationAttempts(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws, team := f.data.Workspace, f.data.Teams[0].ID
	join := func(role string, teams ...string) domain.User {
		_, user := resourceAccessScaleJoin(t, f, role, idgen.New("people-")+"@example.test", role, teams...)
		return user
	}
	guest, mate, hidden := join("guest", team), join("member", team), join("member")
	p := policyDifferentialFixture{scalePlatformFixture: f}
	check := func(ids []string, want bool, teamReads int, retry bool) {
		t.Helper()
		input := domain.ProjectMutationInput{LeadID: &guest.ID, MemberIDs: ids}
		r := p.literalRequest(guest, nil, input)
		r.URL.Path = "/api/projects"
		count, teams, attempts := 0, 0, 0
		r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(q string) {
			if referenceSQLGroup(q) == "directory" {
				count++
			}
			if strings.HasPrefix(q, "SELECT m.team_id,m.user_id,m.role,m.joined_at,") && calledFrom(".ListTeamMembers") {
				teams++
			}
		}))
		decide := f.service.boundedProjectBodyPredicate(r, ws.URLKey, guest.ID, "", true)
		got := f.service.boundedRecordDecision(r, ws.URLKey, guest.ID, "", "", func(a store.AccessContext, d domain.Bootstrap) (bool, error) {
			attempts++
			old, err := projectPeopleIndividually(f.service, p.literalRequest(guest, nil, input), a, input)
			if err != nil {
				t.Fatal(err)
			}
			ok, err := decide(a, d)
			if err != nil || ok != old {
				t.Fatalf("attempt %d: previous=%t current=%t err=%v", attempts, old, ok, err)
			}
			if retry && attempts == 1 {
				if !ok {
					t.Fatal("teammate missing on first attempt")
				}
				if err := repo.SetTeamMembership(t.Context(), ws.ID, team, mate.ID, "member", false); err != nil {
					t.Fatal(err)
				}
				return false, store.ErrResourceAccessChanged
			}
			return ok, nil
		})
		if got != want || count != attempts || teams != teamReads || retry && attempts != 2 {
			t.Fatalf("allowed=%t attempts=%d directory=%d team reads=%d", got, attempts, count, teams)
		}
	}
	check([]string{guest.ID}, true, 0, false)
	check([]string{mate.ID, mate.ID}, true, 1, false)
	check([]string{mate.ID, hidden.ID}, false, 1, false)
	check([]string{mate.ID}, false, 2, true)
}

func TestProjectPeopleFormerDirectoryPerAttempt(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws, viewer := f.data.Workspace, f.data.Viewer
	former := func() string {
		_, user := resourceAccessScaleJoin(t, f, "Former", idgen.New("former-")+"@example.test", "member", f.data.Teams[0].ID)
		if err := repo.RemoveMember(t.Context(), ws.ID, user.ID); err != nil {
			t.Fatal(err)
		}
		return user.ID
	}
	lead, member := former(), former()
	p := policyDifferentialFixture{scalePlatformFixture: f}
	for _, last := range []string{lead, "unknown"} {
		input := domain.ProjectMutationInput{LeadID: &lead, MemberIDs: []string{member, last}}
		r := p.literalRequest(viewer, nil, input)
		r.URL.Path = "/api/projects"
		reads, attempts := 0, 0
		r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(q string) {
			if strings.HasPrefix(q, "SELECT 1 FROM workspace_memberships WHERE workspace_id=") && calledFrom(".BeginFormerMembersRead") {
				reads++
			}
		}))
		decide := f.service.boundedProjectBodyPredicate(r, ws.URLKey, viewer.ID, "", true)
		got := f.service.boundedRecordDecision(r, ws.URLKey, viewer.ID, "", "", func(a store.AccessContext, d domain.Bootstrap) (bool, error) {
			attempts++
			ok, err := decide(a, d)
			if err != nil || ok != (last == lead) || reads != attempts {
				t.Fatalf("attempt %d: allowed=%t reads=%d err=%v", attempts, ok, reads, err)
			}
			if attempts == 1 {
				return false, store.ErrResourceAccessChanged
			}
			return ok, nil
		})
		if attempts != 2 || got != (last == lead) {
			t.Fatalf("attempts=%d allowed=%t", attempts, got)
		}
	}
}

func TestProjectPeopleWriteDifferential(t *testing.T) {
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, cfg)
	f := resourceAccessScaleFixture(t, repo)
	p := policyDifferentialFixture{scalePlatformFixture: f}
	ws, team := f.data.Workspace, f.data.Teams[0].ID
	ctx := t.Context()
	_, former := resourceAccessScaleJoin(t, f, "Former", idgen.New("former-")+"@example.test", "member", team)
	_, member := resourceAccessScaleJoin(t, f, "Member", idgen.New("person-")+"@example.test", "member", team)
	if err := repo.RemoveMember(ctx, ws.ID, former.ID); err != nil {
		t.Fatal(err)
	}
	reader := &scaleDatabase{config: cfg}
	t.Cleanup(func() {
		if reader.reader != nil {
			reader.reader.Close()
		}
	})
	id := idgen.New("people-project-")
	at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	version := func(ref string) int64 {
		v, gone, err := repo.RecordVersion(ctx, ws.URLKey, store.RecordKey{Kind: "projects", ID: ref})
		n, parse := strconv.ParseInt(v, 10, 64)
		if err != nil || gone || parse != nil {
			t.Fatalf("project version %q deleted=%t err=%v", v, gone, err)
		}
		return n
	}
	run := func(create, original bool, ids []string, want int) any {
		t.Helper()
		if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), ws.URLKey, "test.people", "", nil, func(d *domain.Bootstrap) error {
			d.Projects = []domain.Project{{ID: id, Name: "Original", SlugID: "original-123456789abc", TeamIDs: []string{team}, MemberIDs: []string{former.ID}, Status: d.ProjectStatuses[0], CreatedAt: at, UpdatedAt: at,
				DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "prior", ProjectID: id, Description: "History", Author: f.data.Viewer, CreatedAt: at}}}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		method, path, ref := "PATCH", "/api/projects/"+id, id
		input := domain.ProjectMutationInput{LeadID: &member.ID, MemberIDs: ids}
		if create {
			method, path, ref = "POST", "/api/projects", ""
			name := "New"
			input.Name, input.TeamIDs = &name, []string{team}
		}
		r := issueChildAuthorizationRequest(p, member, nil, method, path, ref, "", input)
		r, closeReads := beginRequestResourceReads(r)
		defer closeReads()
		before, head := version(id), issueGoldenHead(t, repo, ws.URLKey)
		start := time.Now()
		decide := f.service.boundedProjectBodyPredicate(r, ws.URLKey, member.ID, ref, create)
		if original {
			decide = func(a store.AccessContext, _ domain.Bootstrap) (bool, error) {
				if !create {
					if ok, err := f.service.boundedProjectAllowed(r, a, id); err != nil || !ok {
						return false, err
					}
				}
				if create && !a.TeamContentAllowed(team) {
					return false, nil
				}
				return projectPeopleIndividually(f.service, r, a, input)
			}
		}
		w := httptest.NewRecorder()
		if !f.service.boundedRecordDecision(r, ws.URLKey, member.ID, "", "", decide) {
			w.WriteHeader(http.StatusForbidden)
		} else if create {
			f.service.createProject(w, r)
		} else {
			f.service.updateProject(w, r)
		}
		if w.Code != want {
			t.Fatalf("%s original=%t HTTP %d want %d", method, original, w.Code, want)
		}
		changes, err := repo.WorkspaceChanges(ctx, ws.ID, head, 100)
		if err != nil || changes.HasMore || changes.ResyncRequired {
			t.Fatalf("project events: %v", err)
		}
		delta := version(id) - before
		var project domain.Project
		if want < 300 {
			if json.Unmarshal(w.Body.Bytes(), &project) != nil || !slices.Equal(project.MemberIDs, ids) || project.Lead == nil || project.Lead.ID != member.ID {
				t.Fatal("unexpected project people")
			}
			if create {
				delta = version(project.ID)
			}
			if delta != 1 || len(changes.Records) != 1 || changes.Records[0].Event.AggregateID != project.ID {
				t.Fatalf("version delta=%d events=%d", delta, len(changes.Records))
			}
		} else if delta != 0 || len(changes.Records) != 0 {
			t.Fatal("refused project changed")
		}
		var events []domain.DomainEvent
		for _, change := range changes.Records {
			stored, err := repo.Events(ctx, change.Event.AggregateID)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(stored, func(e domain.DomainEvent) bool { return e.ID == change.Event.ID })
			if i < 0 {
				t.Fatal("missing stored project event")
			}
			events = append(events, stored[i])
		}
		raw := string(mustJSON(t, []any{w.Code, w.Body.String(), delta, events, scaleProjectUpdateRows(t, reader, ws.URLKey)}))
		if create && want < 300 {
			if project.ID == "" || project.SlugID == "" {
				t.Fatal("missing created identity")
			}
			raw = strings.NewReplacer(project.ID, "<created>", project.SlugID, "<slug>").Replace(raw)
		}
		return scaleProjectUpdateNormalize(t, json.RawMessage(raw), nil, start, time.Now())
	}
	for _, tc := range []struct {
		create bool
		ids    []string
		want   int
	}{
		{false, []string{former.ID, member.ID}, 200}, {true, []string{member.ID, f.data.Viewer.ID}, 201},
		{true, []string{member.ID, former.ID}, 400}, {false, []string{member.ID, "unknown"}, 403},
	} {
		old := run(tc.create, true, tc.ids, tc.want)
		if got := run(tc.create, false, tc.ids, tc.want); !reflect.DeepEqual(old, got) {
			t.Fatalf("project outcome changed for create=%t status=%d", tc.create, tc.want)
		}
	}
}
