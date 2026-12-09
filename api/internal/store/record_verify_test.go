package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestRecordMutationPreservesInputsAndPublication(t *testing.T) {
	for _, phase := range []string{"warm", "reopened"} {
		t.Run(phase, func(t *testing.T) {
			repo, config := scaleOwnedStore(t)
			ctx := t.Context()
			workspace := repo.Bootstrap().Workspace
			const slug = "new-123456789012"
			if err := repo.MutateWorkspace(WithColdWork(ctx, "project record fixture"), workspace.URLKey, "project_record.seed", "", nil, func(data *domain.Bootstrap) error {
				data.Projects = []domain.Project{
					{ID: "p", Name: "target", Description: "before", SlugID: slug},
					{ID: "other", Name: "unrelated"},
					{ID: "dependency", Name: "must be present"},
				}
				data.Webhooks = []domain.Webhook{{ID: "project-webhook", Enabled: true, URL: "https://example.test/workflow"}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			historicalID, editedID := idgen.New("historical-"), idgen.New("edited-")
			if err := repo.AppendAuditEntries(ctx, workspace.ID, domain.AuditLogEntry{ID: historicalID, ResourceID: "p"}); err != nil {
				t.Fatal(err)
			}
			if phase == "reopened" {
				var err error
				repo, err = OpenDatabaseContext(ctx, config)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = repo.Close() })
			}
			scope := MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: "p"}}, Read: []RecordKey{{Kind: "projects", ID: "dependency"}}}
			writeCtx := WithMetadataRecords(ctx, scope)
			var publishedEvents []domain.DomainEvent
			repo.SetWebhookSink(func(_ string, event domain.DomainEvent) { publishedEvents = append(publishedEvents, event) })
			before, err := repo.RecordJournalHead(ctx, workspace.ID)
			if err != nil {
				t.Fatal(err)
			}
			type child struct{ ID string }
			alias := &child{}
			payload := struct{ Child *child }{Child: alias}
			keys := []string{"existing"}
			if err := repo.MutateWorkspace(writeCtx, workspace.URLKey, "project.updated", "p", payload, func(input *domain.Bootstrap) error {
				if len(input.Projects) != 2 || input.Projects[0].ID != "p" || input.Projects[1].Name != "must be present" {
					t.Fatalf("callback inputs = %+v", input.Projects)
				}
				payload.Child.ID = idgen.New("child_")
				input.Projects[0].Description = payload.Child.ID
				keys = append(keys, "object-to-delete")
				input.AuditLog = []domain.AuditLogEntry{{ID: editedID, ResourceID: "p"}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			head, err := repo.RecordJournalHead(ctx, workspace.ID)
			if err != nil || head == before || !slices.Equal(keys, []string{"existing", "object-to-delete"}) || alias.ID == "" {
				t.Fatalf("committed cursor and callback output = %q, %v, %q (%v)", head, keys, alias.ID, err)
			}
			refused := errors.New("reject project edit")
			if err := repo.MutateWorkspace(writeCtx, workspace.URLKey, "project.updated", "p", nil, func(input *domain.Bootstrap) error {
				input.Projects[0].Description = "must not persist"
				return refused
			}); !errors.Is(err, refused) {
				t.Fatalf("discarded callback returned %v", err)
			}
			if after, err := repo.RecordJournalHead(ctx, workspace.ID); err != nil || head != after {
				t.Fatalf("refused callback advanced the journal %q to %q (%v)", head, after, err)
			}
			projects := storedState(t, repo, workspace.URLKey).Projects
			if len(projects) != 3 || projects[0].ID != "p" || projects[0].Description != alias.ID || projects[0].SlugID != slug ||
				projects[1].Name != "unrelated" || projects[2].Name != "must be present" {
				t.Fatalf("stored projects lost order, identity or committed data: %+v", projects)
			}
			events, _, err := repo.EventsPage(ctx, workspace.ID, "p", "", 2)
			var published struct{ Child *child }
			var previous map[string]string
			if err != nil || len(events) != 1 || len(publishedEvents) != 1 || publishedEvents[0].ID != events[0].ID ||
				events[0].Type != "project.updated" || json.Unmarshal(events[0].Payload, &published) != nil ||
				published.Child == nil || published.Child.ID != alias.ID || json.Unmarshal(events[0].PreviousValues, &previous) != nil || previous["description"] != "before" {
				t.Fatalf("stored event lost its previous value or child identity: %+v (%v)", events, err)
			}
			audit, err := repo.ListAuditEntries(ctx, workspace.ID, AuditQuery{ResourceID: "p"})
			if err != nil || len(audit) != 2 || audit[0].ID != editedID || audit[1].ID != historicalID {
				t.Fatalf("stored audit order = %+v (%v)", audit, err)
			}
		})
	}
}

func TestScaleRecordInputOwnershipAtTwentyThousandProjects(t *testing.T) {
	data := scaleRecordFixture()
	selected := metadataRecordSnapshot(data, MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: "target"}}}, []string{"projects"})
	if len(selected.Projects) != 1 {
		t.Fatalf("loaded %d projects", len(selected.Projects))
	}
	selected.Projects[0].Comments[0].Reactions["+1"][0] = "changed"
	if !reflect.DeepEqual(data.Projects[0].Comments[0].Reactions["+1"], []string{"viewer"}) {
		t.Fatal("callback changed the resident record")
	}
}

func TestScaleRecordInputsPreserveOwnedAttribution(t *testing.T) {
	data := domain.Bootstrap{Viewer: domain.User{ID: "viewer", Via: &domain.ActorBot{ID: "agent", Type: "agent", OnBehalfOfID: "viewer", OnBehalfOfName: "Original"}}}
	selected := metadataRecordSnapshot(data, MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: "target"}}}, []string{"projects"})
	if selected.Viewer.Via == data.Viewer.Via || !reflect.DeepEqual(selected.Viewer.Via, data.Viewer.Via) {
		t.Fatal("record callback lost attribution or shares the request's actor pointer")
	}
	selected.Viewer.Via.OnBehalfOfName = "Changed"
	if data.Viewer.Via.OnBehalfOfName != "Original" {
		t.Fatal("record callback changed request attribution")
	}
}

func TestStartupRetainsRepeatedProjectTimestamps(t *testing.T) {
	known := time.Date(2026, 11, 12, 8, 0, 0, 123, time.UTC)
	later := known.Add(time.Hour)
	config := journalScaleDatabaseConfig(t)
	repo, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	f := seedJournalScaleDatabase(t, repo)
	workspace := f.data.Workspace.URLKey
	projects := make([]domain.Project, 128)
	for i := range projects {
		projects[i] = domain.Project{ID: "timestamp-" + strconv.Itoa(i), CreatedAt: known, Description: "existing description: " + known.Format(time.RFC3339Nano)}
		if i%2 == 1 {
			projects[i].CreatedAt = later
		}
	}
	if err := repo.MutateWorkspace(WithColdWork(t.Context(), "timestamp fixture"), workspace, "test.project_timestamps", workspace, nil, func(data *domain.Bootstrap) error {
		data.Projects = projects
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peer, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	check := func(data domain.Bootstrap) {
		t.Helper()
		if len(data.Projects) != len(projects) {
			t.Fatalf("got %d project rows, expected %d", len(data.Projects), len(projects))
		}
		for i, got := range data.Projects {
			want := projects[i]
			if got.ID != want.ID || !got.CreatedAt.Equal(want.CreatedAt) || got.Description != want.Description {
				t.Fatalf("project %d = %s %v %q, want %s %v %q", i, got.ID, got.CreatedAt, got.Description, want.ID, want.CreatedAt, want.Description)
			}
		}
	}
	check(storedState(t, repo, workspace))
	for _, source := range []*SQLiteStore{repo, peer} {
		data, found := source.WorkspaceMetadataForRead(t.Context(), workspace)
		if !found {
			t.Fatal("fixture workspace is missing")
		}
		check(data)
	}
}

func TestScaleRecordReloadScopeIsolation(t *testing.T) {
	repo, _ := scaleOwnedStore(t)
	fixture := repo.Bootstrap()
	workspace, target := fixture.Workspace.URLKey, fixture.Projects[0].ID
	if err := repo.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p16.reload_seed", "", nil, func(data *domain.Bootstrap) error {
		for range 70 {
			data.Projects = append(data.Projects, domain.Project{ID: idgen.New("p16-reload-"), Description: "Keep this record"})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The legacy reload normalizes stored display defaults. Establish that
	// full reload as the oracle before comparing the scoped reloads.
	repo.mu.Lock()
	repo.forgetCopyRevisionLocked(workspace)
	repo.mu.Unlock()
	if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	before, _ := repo.WorkspaceMetadata(workspace)
	for _, scope := range []MetadataRecordScope{{Write: []RecordKey{{Kind: "projects", ID: target}}}, {Fields: []string{"projects"}}} {
		ctx := WithMetadataRecords(t.Context(), scope)
		repo.mu.Lock()
		repo.forgetCopyRevisionLocked(workspace)
		repo.mu.Unlock()
		if err := repo.ReloadWorkspace(ctx, workspace); err != nil {
			t.Fatal(err)
		}
		after, _ := repo.WorkspaceMetadata(workspace)
		if !reflect.DeepEqual(before.Projects, after.Projects) || !reflect.DeepEqual(before.Documents, after.Documents) || !reflect.DeepEqual(before.Users, after.Users) {
			t.Fatal("canonical reload installed a partial record selection")
		}
	}
	hydrated, err := repo.HydrateWorkspaceMetadata(t.Context(), workspace, MetadataRecordScope{Read: []RecordKey{{Kind: "projects", ID: target}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(hydrated.Data.Projects) != 1 || hydrated.Data.Projects[0].ID != target {
		t.Fatal("explicit hydration lost its bounded selection")
	}
}

func scaleRecordFixture() domain.Bootstrap {
	data := domain.Bootstrap{Projects: make([]domain.Project, 20000)}
	for i := range data.Projects {
		data.Projects[i] = domain.Project{ID: "p16-" + strconv.Itoa(i), Description: strings.Repeat("body", 512), Comments: []domain.Comment{{Body: "thread", Reactions: map[string][]string{"+1": {"viewer"}}}}}
	}
	data.Projects[0].ID = "target"
	return data
}

func BenchmarkScaleRecordInputs(b *testing.B) {
	data := scaleRecordFixture()
	for _, mode := range []string{"full", "record"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if mode == "full" {
					metadataFieldSnapshot(data, []string{"projects"})
				} else {
					metadataRecordSnapshot(data, MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: "target"}}}, []string{"projects"})
				}
			}
		})
	}
}
