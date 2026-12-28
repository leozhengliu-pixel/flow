package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func TestLinkAuthorizationStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	f := linkFixture(t, 12, 206, 4)
	ws, repo := f.data.Workspace.URLKey, f.repository
	for _, kind := range []string{"projects", "initiatives", "views"} {
		for _, n := range []int{5, 205} {
			path, body := linkPatch(kind, linkIDs(n))
			req := f.request(t, "PATCH", path, body)
			var mu sync.Mutex
			counts := map[string]int{}
			ctx := store.WithSQLStatementObserver(req.Context(), func(q string) {
				mu.Lock()
				defer mu.Unlock()
				counts[linkSQLGroup(q)]++
			})
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, req.WithContext(ctx))
			mu.Lock()
			epochs, points := counts["projectEpoch"], counts["pointEpoch"]
			mu.Unlock()
			if w.Code != 200 || kind != "views" && epochs != 1 || kind == "views" && (epochs != 0 || points != 1) {
				t.Errorf("%s size=%d HTTP %d link epochs=%d point epochs=%d", path, n, w.Code, epochs, points)
			}
		}
	}

	// Pin a replica before adding a page of long project IDs on the writer.
	peer, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	long := make([]string, 95)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.link.pages", "", nil, func(d *domain.Bootstrap) error {
		for i := range long {
			long[i] = fmt.Sprintf("%0180d", i)
			d.Projects = append(d.Projects, domain.Project{ID: long[i], Name: "Long", TeamIDs: []string{f.data.Teams[0].ID}, Status: d.ProjectStatuses[0]})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s := &server{store: peer}
	access, err := peer.ResolveAccess(t.Context(), ws, f.viewer.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	for _, ids := range [][]string{linkIDs(5), linkIDs(205), long} {
		var pages []int
		var seen []string
		epochs := 0
		ctx := rec.BeginRequest(t.Context(), "/api/projects/target", "PATCH")
		stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
		ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			switch linkSQLGroup(q) {
			case "projectEpoch":
				epochs++
			case "projectSource":
				if !strings.Contains(q, "THEN data") {
					return
				}
				size, n := 0, 0
				for _, arg := range args {
					if raw, ok := arg.([]byte); ok {
						arg = string(raw)
					}
					if id, ok := arg.(string); ok && slices.Contains(ids, id) {
						size += len(id)
						n++
						seen = append(seen, id)
					}
				}
				if size > 16<<10 || n > 100 || n == 0 {
					t.Errorf("page: %d keys, %d bytes", n, size)
				}
				pages = append(pages, n)
			}
		})
		req := httptest.NewRequestWithContext(ctx, "PATCH", "/api/projects/target", nil)
		allowed, err := s.boundedAllProjectsAllowed(req, access, ids, false)
		rec.EndRequest(ctx, 200, false, 0)
		rows := stages.Index(int(telemetry.AuthorizationMetadataRows)).FieldByName("rows").Int()
		if rows != int64(len(ids)) {
			t.Errorf("got %d project rows for %d links", rows, len(ids))
		}
		want := (len(ids) + 99) / 100
		if ids[0] == long[0] {
			want = 2
		}
		if err != nil || !allowed || epochs != 1 || len(pages) != want || !slices.Equal(seen, ids) {
			t.Errorf("behind: %d links, allowed=%t err=%v epochs=%d pages=%v", len(ids), allowed, err, epochs, pages)
		}
	}
}

// The previous predicate for a PATCH naming only project links.
func individualLinkDecision(s *server, r *http.Request, kind, ref string) recordPredicate {
	return func(a store.AccessContext, _ domain.Bootstrap) (bool, error) {
		target := s.boundedProjectAllowed
		if kind == "initiatives" {
			target = s.boundedInitiativeAllowed
		}
		if ok, err := target(r, a, ref); err != nil || !ok {
			return false, err
		}
		var ids []string
		if kind == "projects" {
			var input domain.ProjectMutationInput
			if !peekRequestJSON(r, &input) {
				return false, nil
			}
			ids = input.DependencyIDs
		} else {
			var input domain.InitiativeMutationInput
			if !peekRequestJSON(r, &input) || input.ProjectIDs == nil {
				return false, nil
			}
			ids = *input.ProjectIDs
		}
		for _, id := range ids {
			if ok, err := s.boundedProjectAllowed(r, a, id); err != nil || !ok {
				return false, err
			}
		}
		return true, nil
	}
}

func linkState(t *testing.T, db scaleDB, workspace string) []any {
	t.Helper()
	rows, err := db.Query("SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('projects','projectRelations','initiatives','savedViews') ORDER BY field,record_key", workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var result []any
	for rows.Next() {
		var field, id string
		var order int64
		var raw []byte
		if err := rows.Scan(&field, &id, &order, &raw); err != nil {
			t.Fatal(err)
		}
		result = append(result, []any{field, id, order, json.RawMessage(raw)})
	}
	if err := rows.Err(); err != nil || len(result) != 7 {
		t.Fatalf("link rows=%d err=%v", len(result), err)
	}
	return result
}

func TestLinkAuthorizationDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, cfg)
	f := resourceAccessScaleFixture(t, repo)
	db := replayLimitDB(t, &scaleDatabase{config: cfg})
	t.Cleanup(func() { db.Close() })
	ws, team, ctx := f.data.Workspace, f.data.Teams[0].ID, t.Context()
	private := createReferenceTeam(t, f, "LINKS", true)
	_, member := resourceAccessScaleJoin(t, f, "Editor", idgen.New("editor-")+"@example.test", "member", team)
	_, guest := resourceAccessScaleJoin(t, f, "Guest", idgen.New("guest-")+"@example.test", "guest", team)
	at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	ids := linkIDs(2)
	seed := func(t *testing.T, scenario string) {
		t.Helper()
		err := repo.MutateWorkspace(workspaceFixtureContext(ctx), ws.URLKey, "test.link.seed", "", nil, func(d *domain.Bootstrap) error {
			d.Projects = nil
			for _, id := range []string{"reference-project-0000", ids[0], ids[1]} {
				d.Projects = append(d.Projects, domain.Project{ID: id, Name: id, TeamIDs: []string{team}, Status: d.ProjectStatuses[0], CreatedAt: at, UpdatedAt: at})
			}
			target := &d.Projects[0]
			target.DependencyIDs = []string{ids[1], ids[0]}
			target.DescriptionRevisions = []domain.ProjectDescriptionRevision{{ID: "prior", ProjectID: target.ID, Description: "Before", Author: member, CreatedAt: at}}
			d.ProjectRelations = nil
			for i, id := range target.DependencyIDs {
				d.ProjectRelations = append(d.ProjectRelations, domain.ProjectRelation{ID: fmt.Sprintf("prior-%d", i), ProjectID: target.ID, RelatedProjectID: id, Type: "blocked_by", CreatedAt: at, UpdatedAt: at})
			}
			d.Initiatives = []domain.Initiative{{ID: "link-initiative", Name: "Links", Status: "active", LeadTeamID: team, Creator: member, CreatedAt: at, UpdatedAt: at, DescriptionHistory: []domain.InitiativeDescriptionRevision{{ID: "old", Description: "Previous", Editor: member, EditedAt: at}}}}
			d.SavedViews = []domain.SavedView{{ID: "link-view", Name: "Links", Scope: "personal", OwnerID: member.ID, Resource: "issues", CreatedAt: at, UpdatedAt: at}}
			d.Projects[2].PreviousSlugIDs = []string{"previous-link"}
			switch scenario {
			case "hidden", "guest", "behind":
				d.Projects[2].TeamIDs = []string{private.ID}
			case "archived":
				d.Projects[2].ArchivedAt = &at
			case "revoked":
				d.Projects[1].TeamIDs = []string{private.ID}
			case "large":
				d.Projects[2].Description = strings.Repeat("x", store.MetadataRecordPageMaxBytes+1)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if report, err := repo.PrepareBoundedMetadata(ctx); err != nil || !report.Ready || !repo.RecordJournalReady() {
			t.Fatalf("fixture not ready: %v", err)
		}
		if err := repo.RefreshInstalledMetadataSource(ctx, ws.URLKey); err != nil {
			t.Fatal(err)
		}
	}
	run := func(t *testing.T, kind, scenario string, old bool, want int) any {
		t.Helper()
		runName := "new"
		if old {
			runName = "old"
		}
		w := httptest.NewRecorder()
		w.Code = 0 // Keep an unwritten response distinct from HTTP 200.
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("%s status=%d header=%v body=%s", runName, w.Code, w.Header(), w.Body.String())
			}
		})
		user, svc := member, f.service
		if scenario == "guest" {
			user = guest
		}
		peerServer := func() *server {
			peer, err := repo.BoundedMetadataViewForWorkspacesForTesting(ctx, ws.URLKey)
			if err != nil {
				t.Fatal(err)
			}
			return &server{store: peer}
		}
		if scenario == "behind" || scenario == "large" {
			seed(t, "allowed")
			svc = peerServer()
		}
		if scenario == "large" {
			data, found, err := svc.store.WorkspaceMetadataScoped(ctx, ws.URLKey, store.MetadataRecordScope{Fields: []string{"projects", "initiatives"}})
			if err != nil || !found {
				t.Fatalf("%s peer metadata found=%t err=%v", runName, found, err)
			}
			for _, id := range ids {
				checkInitiativeLink(t, runName+" peer before PATCH", data, id, "link-initiative", false)
			}
			project, err := fullProjectByID(&data, "reference-project-0000")
			if err != nil || !slices.Equal(project.DependencyIDs, []string{ids[1], ids[0]}) {
				t.Fatalf("%s peer missing reversed dependencies before PATCH", runName)
			}
		}
		if scenario == "revoked" {
			if err := repo.SetTeamMembership(ctx, ws.ID, private.ID, user.ID, "member", true); err != nil {
				t.Fatal(err)
			}
		}
		seed(t, scenario)
		if scenario == "revoked" {
			svc = peerServer()
		}
		links := slices.Clone(ids)
		switch scenario {
		case "missing":
			links[1] = "unknown-link"
		case "alias":
			links[1] = "previous-link"
		case "duplicate":
			links = append(links, links[0])
		}
		path, body := linkPatch(kind, links)
		ref := path[strings.LastIndex(path, "/")+1:]
		r := issueChildAuthorizationRequest(policyDifferentialFixture{scalePlatformFixture: f}, user, nil, "PATCH", path, ref, "", body)
		if kind == "initiatives" {
			cold, scope := store.WithColdScope(r.Context(), "PATCH /api/initiatives/{id}")
			defer scope.Close()
			r = r.WithContext(cold)
		}
		r, closeReads := beginRequestResourceReads(r)
		defer closeReads()
		var sources int
		r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(q string) {
			if strings.Contains(q, "FROM workspace_metadata_records") && calledFrom(".canonical") {
				sources++
			}
		}))
		field, decide := svc.recordShapePredicate(r, ws.URLKey, user.ID, fallbackShape(r))
		if old && kind != "views" {
			decide = individualLinkDecision(svc, r, kind, ref)
		}
		version := func(field, id string) int64 {
			key := store.RecordKey{Kind: field, ID: id}
			v, deleted, err := repo.RecordVersion(ctx, ws.URLKey, key)
			n, parse := strconv.ParseInt(v, 10, 64)
			if err != nil || deleted || parse != nil {
				t.Fatalf("version %q deleted=%t err=%v", v, deleted, err)
			}
			return n
		}
		target := kind
		if kind == "views" {
			target = "savedViews"
		}
		versions := func() [3]int64 {
			return [3]int64{version(target, ref), version("projects", ids[0]), version("projects", ids[1])}
		}
		prior, head, before := versions(), issueGoldenHead(t, repo, ws.URLKey), linkState(t, db, ws.URLKey)
		var headers, attempts int
		var removed bool
		if scenario == "revoked" {
			// Target, first link, second link. Revoke the first grant as the
			// reader admits the second header, without using the store's work pool.
			stop := svc.store.ObserveMetadataWorkForTesting(func(_, _ int, _ bool) {
				if !calledFrom(".projectNodeMode") || !calledFrom(".installed") {
					return
				}
				headers++
				if headers == 3 {
					err := repo.SetTeamMembership(ctx, ws.ID, private.ID, user.ID, "member", false)
					if err != nil {
						t.Error(err)
					}
					removed = err == nil
				}
			})
			defer stop()
		}
		start := time.Now()
		ok := svc.boundedRecordDecision(r, ws.URLKey, user.ID, field, ref, func(a store.AccessContext, d domain.Bootstrap) (bool, error) {
			attempts++
			allowed, err := decide(a, d)
			if err != nil && !(scenario == "revoked" && attempts == 1 && errors.Is(err, store.ErrResourceAccessChanged)) {
				t.Fatalf("unexpected decision error: %v", err)
			}
			return allowed, err
		})
		if scenario == "revoked" && (!removed || attempts != 2) {
			t.Fatalf("removed=%t attempts=%d headers=%d", removed, attempts, headers)
		}
		if (scenario == "behind" || scenario == "large") && sources == 0 {
			t.Fatal("expected canonical project reads")
		}
		if !ok {
			if !writeResourceAuthorizationFailure(w, r) {
				writeError(w, 403, "This resource is outside your teams")
			}
		} else {
			switch kind {
			case "projects":
				svc.updateProject(w, r)
			case "initiatives":
				svc.updateInitiative(w, r)
			case "views":
				svc.updateSavedView(w, r)
			}
		}
		if w.Code != want || w.Header().Get("Content-Type") == "" {
			t.Fatalf("%s expected a written HTTP %d response with Content-Type", runName, want)
		}
		changes, err := repo.WorkspaceChanges(ctx, ws.ID, head, 100)
		if err != nil || changes.HasMore || changes.ResyncRequired {
			t.Fatalf("changes: %v", err)
		}
		after, delta := linkState(t, db, ws.URLKey), versions()
		for i := range delta {
			delta[i] -= prior[i]
		}
		aggregate := ref
		if scenario == "revoked" {
			aggregate = private.ID
		}
		if want == 200 {
			if delta[0] != 1 || len(changes.Records) != 1 {
				t.Fatalf("%s delta=%v events=%d", runName, delta, len(changes.Records))
			}
			// The next seed computes a delta from the owner's installed copy.
			// Include this peer's edit so the seed restores the starting links.
			if svc.store != repo {
				if err := repo.ReloadWorkspace(ctx, ws.URLKey); err != nil {
					t.Fatalf("%s reload after peer edit: %v", runName, err)
				}
			}
		} else {
			if delta != [3]int64{} || !reflect.DeepEqual(before, after) {
				t.Fatal("refusal changed state")
			}
			if scenario == "revoked" {
				if len(changes.Records) != 1 || changes.Records[0].Event.Type != "team_member.cleaned_up" {
					t.Fatal("expected only the membership cleanup")
				}
			} else if len(changes.Records) != 0 {
				t.Fatal("refusal emitted events")
			}
		}
		var events []any
		for _, change := range changes.Records {
			stored, err := repo.Events(ctx, aggregate)
			if err != nil {
				t.Fatal(err)
			}
			idx := slices.IndexFunc(stored, func(e domain.DomainEvent) bool { return e.ID == change.Event.ID })
			if idx < 0 || change.Event.ID == "" || change.Event.AggregateID != aggregate || change.Seq != head+1 {
				t.Fatal("event identity or order changed")
			}
			event := stored[idx]
			events = append(events, []any{event.Type, event.AggregateID, change.ActorID, event.Payload, event.PreviousValues, map[string]any{"createdAt": event.CreatedAt}})
		}
		var result map[string]any
		decoder := json.NewDecoder(bytes.NewReader(w.Body.Bytes()))
		decoder.UseNumber()
		if err := decoder.Decode(&result); err != nil {
			t.Fatal(err)
		}
		delete(result, "requestId")
		if want == 200 && result["id"] != ref {
			t.Fatal("wrong record in answer")
		}
		return linkOutcome(t, []any{w.Code, result, after, delta, events}, start, time.Now())
	}
	for _, tc := range []struct {
		kind, scenario string
		want           int
	}{
		{"projects", "allowed", 200}, {"projects", "archived", 200}, {"projects", "duplicate", 200},
		{"projects", "hidden", 403}, {"projects", "missing", 403}, {"projects", "guest", 403},
		{"projects", "alias", 400}, {"projects", "behind", 403}, {"projects", "revoked", 403},
		{"projects", "large", 200},
		{"initiatives", "allowed", 200}, {"initiatives", "hidden", 403}, {"initiatives", "missing", 403},
		{"initiatives", "behind", 403}, {"initiatives", "large", 200},
		{"views", "allowed", 200}, {"views", "missing", 200}, {"views", "guest", 403},
	} {
		t.Run(tc.kind+"/"+tc.scenario, func(t *testing.T) {
			old := run(t, tc.kind, tc.scenario, true, tc.want)
			if got := run(t, tc.kind, tc.scenario, false, tc.want); !reflect.DeepEqual(old, got) {
				t.Fatal("answer, records, versions or events changed")
			}
		})
	}
}

func linkOutcome(t *testing.T, value any, start, end time.Time) any {
	t.Helper()
	var result any
	dec := json.NewDecoder(bytes.NewReader(mustJSON(t, value)))
	dec.UseNumber()
	if err := dec.Decode(&result); err != nil {
		t.Fatal(err)
	}
	var visit func(any)
	visit = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, item := range v {
				visit(item)
			}
		case map[string]any:
			for key, item := range v {
				if str, ok := item.(string); ok {
					if at, err := time.Parse(time.RFC3339Nano, str); err == nil && !at.Before(start) && !at.After(end) {
						v[key] = "<clock>"
					}
				} else {
					visit(item)
				}
			}
		}
	}
	visit(result)
	return result
}
