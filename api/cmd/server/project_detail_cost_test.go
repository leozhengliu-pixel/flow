package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"

	traces "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestScaleProjectDetailRequestWork(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) { checkProjectDetailRequestWork(t, repo) })
	}
}

func checkProjectDetailRequestWork(t *testing.T, repo *store.SQLiteStore) {
	t.Helper()
	f := resourceAccessScaleFixture(t, repo)
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	workspace := f.data.Workspace.URLKey
	project, clientID := idgen.New("project-310-"), idgen.New("fixture-oauth-")
	var secret string
	seed := func(projects, teams, apps int) {
		t.Helper()
		// Exercise a due last-used write at each size regardless of seed time.
		secret = idgen.New("fixture-310-")
		key := domain.APIKey{ID: idgen.New("key-310-"), SecretHash: secretHash(secret), CreatorID: f.data.Viewer.ID,
			OAuthClientID: clientID, AuthorizationID: idgen.New("grant-310-"), Scopes: []string{"read"}, CreatedAt: time.Now().UTC()}
		err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.project_detail_seed", "", nil, func(data *domain.Bootstrap) error {
			if projects == 0 {
				data.Projects = append(data.Projects, domain.Project{ID: project, Name: "Measured project", TeamIDs: []string{f.data.Teams[0].ID}})
				data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: clientID, ClientID: clientID, Scopes: []string{"read"}})
			}
			data.APIKeys = append(data.APIKeys, key)
			data.OAuthAuthorizations = append(data.OAuthAuthorizations, domain.OAuthAuthorization{ID: key.AuthorizationID, ClientID: clientID, UserID: key.CreatorID, Scopes: []string{"read"}})
			body := strings.Repeat("Unrelated project description. ", 256)
			for i := range projects {
				id := fmt.Sprintf("%s-extra-project-%04d", project, i)
				data.Projects = append(data.Projects, domain.Project{ID: id, Name: id, Description: body, TeamIDs: []string{f.data.Teams[0].ID}})
			}
			for i := range teams {
				id := fmt.Sprintf("%s-extra-team-%04d", project, i)
				data.Teams = append(data.Teams, domain.Team{ID: id, Name: id, Key: fmt.Sprintf("S%04d", i)})
				data.TeamSettings[id] = domain.TeamSettings{TeamID: id, Access: "public"}
			}
			for i := range apps {
				id := fmt.Sprintf("%s-extra-app-%04d", project, i)
				data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: id, ClientID: id, Name: id, Scopes: []string{"read"}, Description: strings.Repeat("Unrelated application. ", 100)})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	drainActivity := func() {
		t.Helper()
		if err := repo.DrainCredentialActivity(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	const samples = 9
	const staleSamples = 25
	batches := make(chan *traces.ExportTraceServiceRequest, 4+3*samples+2*staleSamples)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		batch := &traces.ExportTraceServiceRequest{}
		if raw, err := io.ReadAll(r.Body); err != nil || proto.Unmarshal(raw, batch) != nil {
			t.Error("could not decode project detail trace batch")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case batches <- batch:
		default:
			t.Error("too many project detail trace batches")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer collector.Close()
	const route = "/api/projects/{id}"
	const pattern = "GET " + route
	rec, err := telemetry.New(telemetry.Options{Enabled: true, SampleRate: 1, Routes: []string{route},
		Targets: [3]telemetry.Target{{}, {URL: collector.URL + "/v1/traces", Interval: 20 * time.Millisecond}}})
	if err != nil {
		t.Fatal(err)
	}
	projectHandler := func(reader *store.SQLiteStore) http.Handler {
		service := &server{store: reader}
		mux := http.NewServeMux()
		mux.HandleFunc(pattern, service.getProjectRecord)
		return telemetryHandler(rec, mux, service.authenticate(mux), false)
	}
	handler := projectHandler(repo)
	type observation struct {
		name           string
		statements     []string
		teamHeaders    int
		scopedTeams    bool
		indexedAliases bool
	}
	var measured []observation
	request := func(reader *store.SQLiteStore, next http.Handler, bearer, fallback bool) observation {
		t.Helper()
		r := scaleSmallReadRequest(f, "/api/projects/"+project)
		if bearer {
			r.Header.Del("Cookie")
			r.Header.Set("Authorization", "Bearer "+secret)
		}
		ctx := r.Context()
		if fallback {
			ctx = context.WithValue(ctx, legacyPointRouteKey{}, true)
		}
		var got observation
		got.scopedTeams = true
		r = r.WithContext(store.WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
			got.statements = append(got.statements, query)
			got.indexedAliases = got.indexedAliases || strings.Contains(query, "FROM metadata_catalog_relations")
			if strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=") &&
				len(args) >= 3 && (args[len(args)-2] == "teams" || args[len(args)-2] == "teamSettings") {
				got.teamHeaders++
				got.scopedTeams = got.scopedTeams && args[len(args)-1] == f.data.Teams[0].ID
			}
			if strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key=? AND field='teams'") ||
				strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key=? AND field='teamSettings'") ||
				strings.Contains(query, "LEFT JOIN team_memberships t ON t.workspace_id=m.workspace_id AND t.user_id=m.user_id") {
				got.scopedTeams = false
			}
		}))
		w := httptest.NewRecorder()
		decodes := reader.WorkspaceMetadataDecodes()
		next.ServeHTTP(w, r)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Measured project") {
			t.Fatalf("project detail returned %d", w.Code)
		}
		if reader.MetadataWorkUsedForTesting() != 0 || reader.WorkspaceMetadataDecodes() != decodes {
			t.Fatal("detail retained metadata work or decoded the workspace")
		}
		return got
	}
	rec.Start()
	defer rec.Close(t.Context())
	statementCounts := map[string]int{}
	measure := func(reader *store.SQLiteStore, next http.Handler, name string, bearer, fallback bool, count int) {
		t.Helper()
		limit := map[string]int{"small/session": 11, "large/session": 11, "small/bearer": 14, "large/bearer": 14,
			"large/fallback": 38, "stale/small/session": 36, "stale/small/bearer": 39, "stale/large/session": 36, "stale/large/bearer": 39}[name]
		stale := strings.HasPrefix(name, "stale/")
		firstUse := bearer && !fallback && !stale
		var before store.PeerWorkspaceState
		if firstUse {
			var err error
			before, err = repo.WorkspacePeerState(t.Context(), workspace)
			if err != nil || !before.Current {
				t.Fatalf("%s did not start with current metadata: %+v, %v", name, before, err)
			}
		}
		for sample := range count {
			got := request(reader, next, bearer, fallback)
			if len(got.statements) > limit {
				t.Fatalf("%s issued %d SQL statements, want at most %d", name, len(got.statements), limit)
			}
			if sample > 0 && len(got.statements) != statementCounts[name] {
				t.Fatalf("%s issued %d SQL statements, first sample issued %d", name, len(got.statements), statementCounts[name])
			}
			statementCounts[name] = len(got.statements)
			var principals, stamps int
			for _, query := range got.statements {
				if strings.Contains(query, "FROM workspace_memberships m JOIN auth_users") {
					principals++
				}
				if strings.Contains(query, "FROM workspace_states CROSS JOIN record_journal_mode") {
					stamps++
				}
			}
			if principals != 1 {
				t.Fatalf("%s loaded resource access %d times, want 1", name, principals)
			}
			wantStamps := 2
			if stale {
				wantStamps++ // Detect the stale installed stamp before taking the SQL snapshot.
			}
			if stamps != wantStamps {
				t.Fatalf("%s checked the access stamp %d times, want %d", name, stamps, wantStamps)
			}
			if (fallback || stale) && (!got.scopedTeams || got.teamHeaders != 2) {
				t.Fatalf("%s did not read only the project's team and settings", name)
			}
			if got.indexedAliases != (fallback || stale) {
				t.Fatalf("%s used the SQL alias index = %t", name, got.indexedAliases)
			}
			got.name = name
			measured = append(measured, got)
			if firstUse && sample == 0 {
				// The serving store can certify the generation after its own
				// activity write. The next sample must still use the point reader.
				drainActivity()
				after, err := repo.WorkspacePeerState(t.Context(), workspace)
				if err != nil || !after.Current || after.MetadataRevision != before.MetadataRevision+1 || after.AuthzEpoch != before.AuthzEpoch {
					t.Fatalf("%s did not publish the last-used write: before=%+v, after=%+v, %v", name, before, after, err)
				}
			}
		}
	}
	measureSize := func(size string, projects, teams, apps, count, staleCount int) {
		t.Helper()
		seed(projects, teams, apps)
		if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		measure(repo, handler, size+"/session", false, false, count)
		measure(repo, handler, size+"/bearer", true, false, count)
		if size == "large" {
			measure(repo, handler, "large/fallback", true, true, count)
		}
		drainActivity()
		// Leave an independent view behind the serving store's next write.
		probe, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.project_detail_drift", "", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.RestrictFileUploads = !data.WorkspaceSettings.RestrictFileUploads
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		staleHandler := projectHandler(probe)
		measure(probe, staleHandler, "stale/"+size+"/session", false, false, staleCount)
		measure(probe, staleHandler, "stale/"+size+"/bearer", true, false, staleCount)
		drainActivity()
	}
	measureSize("small", 0, 0, 0, 1, 1)
	measureSize("large", 1000, 400, 400, samples, staleSamples)
	for _, prefix := range []string{"", "stale/"} {
		for _, credential := range []string{"session", "bearer"} {
			small := statementCounts[prefix+"small/"+credential]
			large := statementCounts[prefix+"large/"+credential]
			if large != small {
				t.Errorf("%slarge/%s issued %d SQL statements, small issued %d", prefix, credential, large, small)
			}
		}
	}
	durations := map[string]map[string][]time.Duration{}
	var traced int
	checkBatch := func(batch *traces.ExportTraceServiceRequest) {
		t.Helper()
		for _, resource := range batch.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				for _, span := range scope.Spans {
					if span.Name == "HTTP request" {
						traced++
					}
					if traced == 0 || traced > len(measured) {
						t.Fatal("unexpected project trace")
					}
					got := measured[traced-1]
					if durations[got.name] == nil {
						durations[got.name] = map[string][]time.Duration{}
						t.Logf("%s SQL statements=%d", got.name, len(got.statements))
					}
					elapsed := time.Duration(span.EndTimeUnixNano - span.StartTimeUnixNano)
					var kind string
					var count int64
					for _, attr := range span.Attributes {
						switch attr.Key {
						case "flow.stage.total_us":
							elapsed = time.Duration(attr.Value.GetIntValue()) * time.Microsecond
						case "flow.stage.count":
							count = attr.Value.GetIntValue()
						case "flow.kind":
							kind = attr.Value.GetStringValue()
						}
					}
					if span.Name == "resource.credential_check" {
						want := "bearer"
						if strings.HasSuffix(got.name, "/session") {
							want = "session"
						}
						if count != 1 || kind != want {
							t.Fatalf("%s credential span has %d checks of kind %q, want one %s", got.name, count, kind, want)
						}
					}
					durations[got.name][span.Name] = append(durations[got.name][span.Name], elapsed)
				}
			}
		}
	}
	// Wait for the live exporter to deliver every trace. Closing the recorder
	// can cancel a batch that has already been taken off its queue.
	deadline := time.After(5 * time.Second)
	for traced < len(measured) {
		select {
		case batch := <-batches:
			checkBatch(batch)
		case <-deadline:
			t.Fatalf("project detail trace count=%d want=%d", traced, len(measured))
		}
	}
	rec.Close(t.Context())
	collector.Close()
	close(batches)
	for batch := range batches {
		checkBatch(batch)
	}
	for _, name := range []string{"small/session", "small/bearer", "stale/small/session", "stale/small/bearer", "large/session", "large/bearer", "large/fallback", "stale/large/session", "stale/large/bearer"} {
		stages := durations[name]
		credential, other := "authentication.session", "authentication.bearer"
		if !strings.HasSuffix(name, "/session") {
			credential, other = other, credential
		}
		if len(stages[credential]) != len(stages["HTTP request"]) || len(stages[other]) != 0 || len(stages["resource.credential_check"]) != len(stages[credential]) {
			t.Fatalf("%s did not distinguish admission and live %s", name, credential)
		}
		if name == "large/fallback" {
			if len(stages["project.detail.fallback_access"]) != samples || len(stages["project.detail.point_policy"]) != 0 {
				t.Fatal("fallback did not report its access resolution")
			}
		} else if len(stages["project.detail.point_policy"]) != len(stages[credential]) || len(stages["project.detail.fallback_access"]) != 0 {
			t.Fatalf("%s did not report one point policy resolution per request", name)
		}
		for _, stage := range []string{"HTTP request", "authentication.session", "authentication.bearer", "authorization", "authorization.workspace_freshness",
			"project.detail.point_policy", "project.detail.point_read", "project.detail.fallback_access", "resource.credential_check", "project.detail.access_check", "db.statement"} {
			if times := durations[name][stage]; len(times) > 0 {
				slices.Sort(times)
				p95 := (95*len(times)+99)/100 - 1
				t.Logf("%s %s n=%d p50=%s p95=%s", name, stage, len(times), times[len(times)/2], times[p95])
			}
		}
	}
}
