package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Triage team moves through the shared team-move kernel (accepted team
// suggestions and auto-applied team suggestions of generation) against the
// member snapshots the scoped writer and its permission check use:
// an assignee who is not on the destination team, a suspended former member
// assignee and subscribers (duplicated), a private destination team the
// actor is or is not on, team membership that differs between the stored
// image and the live rows (changed after the snapshot was taken), membership
// removed concurrently with the move, an actor suspended after the snapshot,
// duplicate team suggestion rows and duplicate stored team member rows.
// Warm and SQL-reloaded runs agree byte for byte and preserve the canonical
// members and teamMembers collections.

func (f scaleIssueUpdateFixture) triageMemberSnapshotsTeamMember(t *testing.T, team, user string, present bool) {
	t.Helper()
	f.exec(t, `DELETE FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?`, f.data.Workspace.ID, team, user)
	if present {
		f.exec(t, `INSERT INTO team_memberships (workspace_id,team_id,user_id,role,joined_at) VALUES (?,?,?,?,?)`,
			f.data.Workspace.ID, team, user, "member", "2026-01-02T03:04:05Z")
	}
}

func (f scaleIssueUpdateFixture) triageMemberSnapshotsStatus(t *testing.T, user, status string) {
	t.Helper()
	f.exec(t, `UPDATE workspace_memberships SET status=? WHERE workspace_id=? AND user_id=?`, status, f.data.Workspace.ID, user)
}

// triageMemberSnapshotsImage edits the stored image only (no membership rows change).
func (f scaleIssueUpdateFixture) triageMemberSnapshotsImage(t *testing.T, edit func(*domain.Bootstrap)) {
	t.Helper()
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "scale_p21.sw401_image", "", nil, func(data *domain.Bootstrap) error {
		edit(data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func triageMemberSnapshotsPrivate(data *domain.Bootstrap) {
	settings := data.TeamSettings["tm-parent"]
	settings.Access = "private"
	data.TeamSettings["tm-parent"] = settings
}

func TestTriageTeamMoveMemberSnapshots(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	workspace := f.data.Workspace.URLKey
	owner, member := f.data.Viewer, f.principals[2].user
	former := f.former
	reset := func(t *testing.T) {
		for _, user := range []string{owner.ID, member.ID} {
			f.triageMemberSnapshotsTeamMember(t, "tm-parent", user, false)
			f.triageMemberSnapshotsStatus(t, user, "active")
		}
	}
	memberRows := func(t *testing.T) string {
		t.Helper()
		root := f.rows(t, `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace)
		if len(root) != 1 {
			t.Fatalf("workspace root rows=%d", len(root))
		}
		var inline struct {
			Members     json.RawMessage `json:"members"`
			TeamMembers json.RawMessage `json:"teamMembers"`
		}
		if err := json.Unmarshal([]byte(root[0][0].(string)), &inline); err != nil {
			t.Fatal(err)
		}
		rows := f.rows(t, `SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('members','teamMembers') ORDER BY field,collection_order,record_key`, workspace)
		return scaleTriageJSON(t, []any{inline, rows})
	}
	assignee := func(user domain.User, subscribers ...string) func(*domain.Issue) {
		return func(issue *domain.Issue) {
			copy := user
			issue.Assignee = &copy
			issue.SubscriberIDs = subscribers
		}
	}
	private := func(image, live []string) func(*testing.T) {
		return func(t *testing.T) {
			reset(t)
			f.triageMemberSnapshotsImage(t, func(data *domain.Bootstrap) {
				triageMemberSnapshotsPrivate(data)
				for _, user := range image {
					data.TeamMembers = append(data.TeamMembers, domain.TeamMember{TeamID: "tm-parent", UserID: user, Role: "member"})
				}
			})
			for _, user := range live {
				f.triageMemberSnapshotsTeamMember(t, "tm-parent", user, true)
			}
		}
	}
	accept := func(user domain.User, suggestion string) func(*server) *httptest.ResponseRecorder {
		return func(service *server) *httptest.ResponseRecorder {
			return f.stateRequest(service, user, nil, f.triage.ID, suggestion, true, false)
		}
	}
	generate := func(service *server) *httptest.ResponseRecorder {
		r := f.literalRequest(owner, nil, nil)
		r, closeOutput := beginRequestResourceReads(r)
		defer closeOutput()
		results, err := service.generateTriageIntelligenceForIssues(r.Context(), workspace, []string{f.triage.ID})
		w := httptest.NewRecorder()
		code := http.StatusOK
		if errors.Is(err, store.ErrNoMutation) {
			code = http.StatusNoContent
		} else if err != nil {
			t.Fatalf("generate bounded=%t: %v", service.store.BoundedMetadataEnabled(), err)
		}
		writeJSON(w, code, results)
		return w
	}
	duplicates := func(t *testing.T) {
		reset(t)
		at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		f.triageMemberSnapshotsImage(t, func(data *domain.Bootstrap) {
			for _, item := range []domain.IssueSuggestion{
				{ID: "tm-s-parent", IssueID: f.triage.ID, Type: "team", State: "active", SuggestedTeamID: "tm-other"},
				{ID: "tm-s-parent", IssueID: f.triage.ID, Type: "team", State: "dismissed", SuggestedTeamID: "tm-parent"},
			} {
				item.StateChangedAt, item.CreatedAt, item.UpdatedAt = at, at, at
				data.IssueSuggestions = append(data.IssueSuggestions, item)
			}
			data.TeamMembers = append(data.TeamMembers,
				domain.TeamMember{TeamID: "tm-parent", UserID: member.ID, Role: "member"},
				domain.TeamMember{TeamID: "tm-parent", UserID: member.ID, Role: "admin"})
		})
	}
	for _, test := range []struct {
		name  string
		opts  scaleTeamMoveOptions
		edit  func(*domain.Issue)
		setup func(*testing.T)
		call  func(*server) *httptest.ResponseRecorder
		code  int
		// team is the issue's team after the call ("" skips the check).
		team string
	}{
		{name: "assignee-not-destination-member", edit: assignee(member, member.ID, former.ID, member.ID), setup: reset,
			call: accept(owner, "tm-s-parent"), code: http.StatusOK, team: "tm-parent"},
		{name: "former-member-assignee", edit: assignee(former, former.ID, former.ID), setup: reset,
			call: accept(owner, "tm-s-parent"), code: http.StatusOK, team: "tm-parent"},
		{name: "member-actor-former-assignee", edit: assignee(former, member.ID), setup: reset,
			call: accept(member, "tm-s-parent"), code: http.StatusOK, team: "tm-parent"},
		{name: "private-destination-member", edit: assignee(member, former.ID), setup: private([]string{owner.ID, owner.ID}, []string{owner.ID}),
			call: accept(owner, "tm-s-parent"), code: http.StatusOK, team: "tm-parent"},
		{name: "private-destination-outsider", edit: assignee(member), setup: private(nil, nil),
			call: accept(owner, "tm-s-parent"), code: http.StatusForbidden},
		{name: "private-destination-member-actor", edit: assignee(former), setup: private([]string{member.ID}, []string{member.ID}),
			call: accept(member, "tm-s-parent"), code: http.StatusOK, team: "tm-parent"},
		{name: "private-destination-left-after-snapshot", edit: assignee(member), setup: private([]string{owner.ID}, nil),
			call: accept(owner, "tm-s-parent"), code: http.StatusForbidden},
		{name: "private-destination-joined-after-snapshot", edit: assignee(member), setup: private(nil, []string{owner.ID}),
			call: accept(owner, "tm-s-parent"), code: http.StatusOK, team: "tm-parent"},
		{name: "member-actor-left-after-snapshot", edit: assignee(member), setup: private([]string{member.ID}, nil),
			call: accept(member, "tm-s-parent"), code: http.StatusForbidden},
		{name: "actor-suspended-after-snapshot", edit: assignee(former), setup: func(t *testing.T) {
			reset(t)
			f.triageMemberSnapshotsStatus(t, member.ID, "suspended")
		}, call: accept(member, "tm-s-parent"), code: http.StatusForbidden},
		{name: "duplicate-suggestions-and-team-members", edit: assignee(member, member.ID, member.ID), setup: duplicates,
			call: accept(member, "tm-s-parent"), code: http.StatusOK, team: "tm-parent"},
		{name: "generate-auto-move-former-assignee", opts: scaleTeamMoveOptions{auto: true, triageIssue: true, project: "tm-p-cross"},
			edit: assignee(former, former.ID, member.ID, former.ID), setup: reset, call: generate, code: http.StatusOK, team: "tm-parent"},
		{name: "generate-auto-move-private-destination", opts: scaleTeamMoveOptions{auto: true, triageIssue: true, project: "tm-p-cross"},
			edit: assignee(member, former.ID), setup: private([]string{member.ID}, nil), call: generate, code: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			f.scaleTriageWriterFixture.prepare = f.prepare(scaleIssueUpdateCase{opts: test.opts, edit: test.edit, setup: test.setup, issue: f.triage.ID})
			defer func() { f.scaleTriageWriterFixture.prepare = nil }()
			defer reset(t)
			outcomes := f.differential(t, test.name, func(service *server) *httptest.ResponseRecorder {
				before := memberRows(t)
				w := test.call(service)
				if after := memberRows(t); after != before {
					t.Fatalf("triage changed canonical membership: %s", policyFirstDifference(before, after))
				}
				return w
			})
			actual := outcomes[0]
			if actual.Code != test.code {
				t.Fatalf("status %d, want %d: %s", actual.Code, test.code, actual.Body)
			}
			if test.team != "" {
				issue := scaleTeamMoveIssue(t, scaleTeamMoveOutcome{State: actual.State.scaleTeamMoveState}, f.triage.ID)
				if issue.Team.ID != test.team || issue.Assignee == nil {
					t.Fatalf("stored issue team %s assignee %v", issue.Team.ID, issue.Assignee)
				}
			}
		})
	}
}

// The private destination's membership removal can land before or after the
// move's authorization. Pin both orders and compare the racing SQL state and
// publications with those outcomes.
func TestTriageTeamMoveMembershipRemovedConcurrently(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	owner := f.data.Viewer
	workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	const teamID = "tm-parent"
	seed := func(t *testing.T) {
		f.triageMemberSnapshotsImage(t, func(data *domain.Bootstrap) {
			triageMemberSnapshotsPrivate(data)
			data.TeamMembers = append(data.TeamMembers, domain.TeamMember{TeamID: teamID, UserID: owner.ID, Role: "member"})
		})
		if err := f.repository.SetTeamMembership(t.Context(), workspaceID, teamID, owner.ID, "member", true); err != nil {
			t.Fatal("add destination team membership", err)
		}
	}
	f.scaleTriageWriterFixture.prepare = f.prepare(scaleIssueUpdateCase{setup: seed, issue: f.triage.ID, edit: func(issue *domain.Issue) {
		// Keep the race about destination authority. Member cleanup has its
		// own assignment and subscription tests.
		if issue.Assignee != nil && issue.Assignee.ID == owner.ID {
			issue.Assignee = nil
		}
		issue.SubscriberIDs = slices.DeleteFunc(issue.SubscriberIDs, func(user string) bool { return user == owner.ID })
	}})
	defer func() { f.scaleTriageWriterFixture.prepare = nil }()
	accept := func(service *server) *httptest.ResponseRecorder {
		return f.stateRequest(service, owner, nil, f.triage.ID, "tm-s-parent", true, false)
	}
	leave := func(t *testing.T, source *store.SQLiteStore) error {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		for {
			err := source.SetTeamMembership(ctx, workspaceID, teamID, owner.ID, "member", false)
			if err == nil {
				return nil
			}
			switch store.DatabaseErrorCode(err) {
			case "mysql_1213", "postgres_40P01", "postgres_40001":
			default:
				if !errors.Is(err, store.ErrConcurrentWrite) {
					return err
				}
			}
			select {
			case <-ctx.Done():
				return errors.Join(ctx.Err(), err)
			case <-time.After(time.Millisecond):
			}
		}
	}
	epoch := func(t *testing.T) string {
		t.Helper()
		value, err := f.repository.AuthzEpoch(t.Context(), workspaceID)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	assertRemoved := func(t *testing.T, before string) {
		t.Helper()
		if _, found, err := f.repository.TeamMembership(t.Context(), workspaceID, teamID, owner.ID); err != nil || found {
			t.Fatal("destination membership survived revocation", found, err)
		}
		if epoch(t) == before {
			t.Fatal("membership revocation did not advance the authorization epoch")
		}
	}
	normalize := func(t *testing.T, got scaleIssueUpdateOutcome, started time.Time) string {
		t.Helper()
		// A move authorized before the revocation can publish after the
		// cleanup. Compare the actual envelopes independently of that order.
		got.State.Events = slices.Clone(got.State.Events)
		slices.SortFunc(got.State.Events, func(a, b []any) int { return cmp.Compare(a[0].(string), b[0].(string)) })
		got.Realtime = scaleIssueUpdateSorted(t, got.Realtime, started)
		got.Webhooks = scaleIssueUpdateSorted(t, got.Webhooks, started)
		return scaleIssueUpdateNormalize(t, got, started)
	}
	for _, source := range []string{"installed", "reopened"} {
		t.Run(source, func(t *testing.T) {
			outcomes := map[int]string{}
			for _, removedFirst := range []bool{true, false} {
				var head int64
				var beforeEpoch string
				got, started := f.run(t, source, func(service *server) *httptest.ResponseRecorder {
					head, beforeEpoch = issueGoldenHead(t, f.repository, workspace), epoch(t)
					if removedFirst {
						if err := leave(t, service.store); err != nil {
							t.Fatal("remove membership before acceptance", err)
						}
						return accept(service)
					}
					w := accept(service)
					if err := leave(t, service.store); err != nil {
						t.Fatal("remove membership after acceptance", err)
					}
					return w
				})
				code, team := http.StatusOK, teamID
				events := []string{"issue.suggestion_accepted", "team_member.cleaned_up"}
				if removedFirst {
					code, team = http.StatusForbidden, f.triage.Team.ID
					events = events[1:]
				}
				if got.Code != code {
					t.Fatalf("removed first=%t status=%d, want %d: %s", removedFirst, got.Code, code, got.Body)
				}
				issue := scaleTeamMoveIssue(t, scaleTeamMoveOutcome{State: got.State.scaleTeamMoveState}, f.triage.ID)
				if issue.Team.ID != team {
					t.Fatalf("status %d persisted team %q, want %q", code, issue.Team.ID, team)
				}
				assertRemoved(t, beforeEpoch)
				f.checkIssueGoldenEvents(t, head, got, events...)
				outcomes[code] = normalize(t, got, started)
			}
			for attempt := range 4 {
				var head int64
				var beforeEpoch string
				got, started := f.run(t, source, func(service *server) *httptest.ResponseRecorder {
					head, beforeEpoch = issueGoldenHead(t, f.repository, workspace), epoch(t)
					var wait sync.WaitGroup
					wait.Add(1)
					go func() {
						defer wait.Done()
						if attempt%2 == 1 {
							time.Sleep(time.Duration(attempt) * time.Millisecond)
						}
						if err := leave(t, service.store); err != nil {
							t.Error(err)
						}
					}()
					w := accept(service)
					wait.Wait()
					return w
				})
				assertRemoved(t, beforeEpoch)
				want, ok := outcomes[got.Code]
				if !ok {
					t.Fatalf("concurrent removal attempt %d returned %d: %s", attempt, got.Code, got.Body)
				}
				if actual := normalize(t, got, started); actual != want {
					t.Fatalf("concurrent removal attempt %d diverged from status %d: %s", attempt, got.Code, policyFirstDifference(want, actual))
				}
				page, err := f.repository.WorkspaceChanges(t.Context(), workspaceID, head, 10)
				if err != nil || page.ResyncRequired || page.HasMore || len(page.Records) != len(got.State.Events) {
					t.Fatal("concurrent removal replay did not cover the committed events", head, len(page.Records), err)
				}
				for index, record := range page.Records {
					if record.Seq != head+int64(index)+1 {
						t.Fatal("concurrent removal left a gap in the event cursor", head, index, record.Seq)
					}
				}
			}
		})
	}
}
