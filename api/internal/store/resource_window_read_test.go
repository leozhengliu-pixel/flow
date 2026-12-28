package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestTrashWindowRowBudget(t *testing.T) {
	data := domain.Bootstrap{Trash: []domain.TrashEntry{{ID: "one", Payload: json.RawMessage(`{}`)}}}
	source, err := captureMetadataLogicalSource(t.Context(), data, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	store := &SQLiteStore{metadataResidency: newMetadataResidency()}
	window := ResourceWindowRead{owner: &ResourceRead{store: store, source: source}}
	defer window.Close()
	// Admit the backing slice exactly, then check the first header reservation.
	backing := uint64(reflect.TypeFor[domain.TrashEntry]().Size())*3 + 256 + 4096
	window.work = resourceWindowMaxWork - backing
	fields := []string{"trash"}
	err = window.readWindowFields(t.Context(), "viewer", fields, fields, nil)
	if window.work != resourceWindowMaxWork || !errors.Is(err, ErrMetadataWorkBudget) || !errors.Is(resourceWindowBudgetError(err), ErrMetadataPageBudget) {
		t.Fatalf("window work %d, row admission %v", window.work, err)
	}
}

func TestTypedWindowDecodeAdmission(t *testing.T) {
	for _, raw := range []string{
		`{"users":[{},null,{},null]}`,
		`{"users":[{"via":null},null]}`,
		`{"documentTemplates":[{},null,{}]}`,
	} {
		cost, err := resourceWindowTypedJSONWork(t.Context(), []byte(raw), reflect.TypeFor[domain.Bootstrap]())
		if err != nil {
			t.Fatal(err)
		}
		untyped, err := metadataAggregatePayloadJSONWork(t.Context(), []byte(raw))
		if err != nil || cost <= untyped+uint64(reflect.TypeFor[domain.Bootstrap]().Size())*2 {
			t.Fatal("typed child container expansion was not charged", cost, untyped, err)
		}
		var data domain.Bootstrap
		if err := json.Unmarshal([]byte(raw), &data); err != nil {
			t.Fatal(err)
		}
		minimum := uint64(reflect.TypeFor[domain.Bootstrap]().Size())*2 +
			uint64(len(data.Users))*uint64(reflect.TypeFor[domain.User]().Size())*2 +
			uint64(len(data.DocumentTemplates))*uint64(reflect.TypeFor[domain.DocumentTemplate]().Size())*2
		if cost < minimum {
			t.Fatal("empty/null typed rows escaped backing storage accounting", cost, minimum)
		}
	}
	store := &SQLiteStore{metadataResidency: newMetadataResidency()}
	read := &ResourceWindowRead{owner: &ResourceRead{store: store}, work: resourceWindowMaxWork - 1}
	if err := read.admitJSON(t.Context(), []byte(`{"users":[null,{},null]}`), reflect.TypeFor[domain.Bootstrap]()); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatal("typed decode crossed refused admission", err)
	}
	read.Close()
	if store.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("refused typed decode leaked")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := resourceWindowTypedJSONWork(ctx, []byte(`{"users":[{},null]}`), reflect.TypeFor[domain.Bootstrap]()); !errors.Is(err, context.Canceled) {
		t.Fatal("typed preflight ignored cancellation", err)
	}
	count := resourceWindowMaxWork/(int(reflect.TypeFor[domain.User]().Size())*2+128) + 1
	dense := []byte(`{"users":[` + strings.Repeat("null,", count) + `null]}`)
	if _, err := resourceWindowTypedJSONWork(t.Context(), dense, reflect.TypeFor[domain.Bootstrap]()); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatal("dense typed null expansion escaped fixed bound", err)
	}
}

func fixTimes(value reflect.Value, at time.Time) {
	if value.Type() == reflect.TypeFor[time.Time]() {
		if !value.Interface().(time.Time).IsZero() {
			value.Set(reflect.ValueOf(at))
		}
		return
	}
	switch value.Kind() {
	case reflect.Pointer:
		if !value.IsNil() {
			fixTimes(value.Elem(), at)
		}
	case reflect.Interface:
		if !value.IsNil() {
			copy := reflect.New(value.Elem().Type()).Elem()
			copy.Set(value.Elem())
			fixTimes(copy, at)
			value.Set(copy)
		}
	case reflect.Struct:
		for i := 0; i < value.NumField(); i++ {
			if value.Type().Field(i).PkgPath == "" {
				fixTimes(value.Field(i), at)
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			fixTimes(value.Index(i), at)
		}
	case reflect.Map:
		iter := value.MapRange()
		for iter.Next() {
			copy := reflect.New(value.Type().Elem()).Elem()
			copy.Set(iter.Value())
			fixTimes(copy, at)
			value.SetMapIndex(iter.Key(), copy)
		}
	}
}

func resourceWindowReadSeed(t *testing.T, f scaleFixture, prefix, body string) {
	t.Helper()
	if err := f.ReloadWorkspace(t.Context(), f.data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 15, 12, 13, 14, 15, time.UTC)
	actor := f.data.Viewer
	actor.Via = &domain.ActorBot{ID: prefix + "actor", Type: "oauthApplication", Name: "Native actor"}
	if err := f.MutateWorkspace(ContextWithActor(WithColdWork(t.Context(), "workspace fixture"), actor), f.data.Workspace.URLKey, "scale_p21.sw121_seed", "", nil, func(data *domain.Bootstrap) error {
		team := data.Teams[0].ID
		data.NextIssueNumber = 73
		data.Projects = []domain.Project{{ID: prefix + "project", Name: "Native\x00project", SlugID: prefix + "current", PreviousSlugIDs: []string{prefix + "old"},
			TeamIDs: []string{team}, LabelIDs: []string{prefix + "label"}, Description: body, Resources: []domain.ProjectResource{{ID: prefix + "resource", Title: "Keep resource"}},
			Milestones: []domain.ProjectMilestone{{ID: prefix + "milestone", Description: body}}, Comments: []domain.Comment{{Body: body}},
			DescriptionRevisions: []domain.ProjectDescriptionRevision{{Description: body}}, CreatedAt: at, UpdatedAt: at}}
		data.Initiatives = []domain.Initiative{{ID: prefix + "initiative", Name: "Initiative", Description: body, Creator: actor,
			ProjectIDs: []string{prefix + "project"}, DescriptionHistory: []domain.InitiativeDescriptionRevision{{Description: body}},
			Resources: []domain.InitiativeResource{{ID: prefix + "resource", Title: "Keep resource"}}, CreatedAt: at}}
		doc := domain.Document{ID: prefix + "document", SlugID: prefix + "doc-current", PreviousSlugIDs: []string{prefix + "doc-old"}, Title: "Document",
			Creator: actor, TeamIDs: []string{team}, ProjectIDs: []string{prefix + "project"}, Content: body, ContentState: body,
			ContentData: map[string]any{"body": body}, Revisions: []domain.DocumentRevision{{Content: body}}, CreatedAt: at, UpdatedAt: at}
		data.Documents = []domain.Document{doc}
		data.Cycles = []domain.Cycle{{ID: prefix + "cycle", Name: "Cycle", TeamID: team, Description: body, Resources: []domain.CycleResource{}, CreatedAt: at}}
		payload, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		data.Trash = []domain.TrashEntry{{ID: prefix + "trash", ResourceType: "document", ResourceID: doc.ID, Title: doc.Title, Payload: payload,
			DeletedBy: actor, DeletedAt: at, ExpiresAt: at.AddDate(0, 0, 30), Links: &domain.TrashLinks{}}}
		issue, err := json.Marshal(map[string]any{"issue": domain.Issue{ID: prefix + "issue", Description: body,
			Permissions: []domain.IssuePermission{{SubjectType: "user", SubjectID: actor.ID, Role: "viewer"}}}})
		if err != nil {
			return err
		}
		data.Trash = append(data.Trash, domain.TrashEntry{ID: prefix + "shared", ResourceType: "issue", ResourceID: prefix + "issue",
			Payload: issue, DeletedBy: actor, DeletedAt: at, ExpiresAt: at.AddDate(0, 0, 30)})
		data.DocumentTemplates = []domain.DocumentTemplate{{ID: prefix + "template", Name: "Keep template", Content: "Complete template content"}}
		data.Settings[prefix+"native"] = map[string]any{"integer": int64(9007199254740993), "time": at, "empty": []string{}, "nil": []string(nil)}
		// Stable encoded timestamp widths matter to canonical byte admission,
		// in addition to the native auxiliary cost equality checked below.
		selected := reflect.ValueOf(data).Elem()
		for _, name := range append([]string{"workspace", "viewer"}, resourceWindowCoreFields...) {
			index, _, _ := metadataLogicalField(name)
			fixTimes(selected.Field(index), at)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func assertResourceWindowSeed(t *testing.T, read *ResourceWindowRead, prefix, kind, revision string) {
	t.Helper()
	data := read.Data
	if read.Revision != revision {
		t.Fatal("window revision changed", kind, read.Revision, revision)
	}
	if len(data.DocumentTemplates) != 1 || data.DocumentTemplates[0].ID != prefix+"template" || data.DocumentTemplates[0].Content != "Complete template content" {
		t.Fatal("window omitted a selected template", kind)
	}
	collections, err := resourceWindowCollections(kind)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(collections, "documents") {
		if len(data.Documents)+len(data.Projects)+len(data.Initiatives)+len(data.Cycles)+len(data.Trash) != 0 {
			t.Fatal("membership window included portfolio records", kind)
		}
		return
	}
	if len(data.Documents) != 1 || len(data.Projects) != 1 || len(data.Initiatives) != 1 || len(data.Cycles) != 1 {
		t.Fatal("seeded portfolio headers missing", kind)
	}
	doc, project, initiative, cycle := data.Documents[0], data.Projects[0], data.Initiatives[0], data.Cycles[0]
	if doc.ID != prefix+"document" || doc.SlugID != prefix+"doc-current" || !slices.Equal(doc.PreviousSlugIDs, []string{prefix + "doc-old"}) ||
		doc.Title != "Document" || doc.Content != "" || doc.ContentState != "" || doc.ContentData != nil || len(doc.Revisions) != 0 {
		t.Fatal("document header or redaction changed", kind)
	}
	if project.ID != prefix+"project" || project.Description != "" || len(project.Comments)+len(project.Milestones)+len(project.DescriptionRevisions) != 0 ||
		len(project.Resources) != 1 || project.Resources[0].Title != "Keep resource" ||
		initiative.ID != prefix+"initiative" || initiative.Description != "" || len(initiative.DescriptionHistory) != 0 ||
		len(initiative.Resources) != 1 || initiative.Resources[0].Title != "Keep resource" || cycle.ID != prefix+"cycle" || cycle.Description != "" {
		t.Fatal("portfolio header or redaction changed", kind)
	}
	if kind == "trash" {
		if len(data.Trash) != 2 || data.Trash[0].ID != prefix+"trash" || data.Trash[0].Links != nil || strings.Contains(string(data.Trash[0].Payload), "Excluded") {
			t.Fatal("trash identity or redaction changed")
		}
		shared := data.Trash[1]
		var header resourceWindowTrashHeader
		if shared.ID != prefix+"shared" || strings.Contains(string(shared.Payload), "Excluded") ||
			json.Unmarshal(shared.Payload, &header) != nil || header.Issue == nil || len(header.Issue.Permissions) != 1 ||
			header.Issue.Permissions[0].SubjectID != shared.DeletedBy.ID || header.Issue.Permissions[0].Role != "viewer" {
			t.Fatal("trash access needs the stored share without the issue body")
		}
	} else if len(data.Trash) != 0 {
		t.Fatal("portfolio window included trash", kind)
	}
}

func TestWindowNativeSourceAndPayload(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, prefix := f.data.Workspace.URLKey, idgen.New("sw121-native-")
	resourceWindowReadSeed(t, f, prefix, strings.Repeat("Excluded payload and body. ", 1000))
	stamp, err := readMetadataStamp(t.Context(), f.db, workspace)
	if err != nil {
		t.Fatal(err)
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	revision := fmt.Sprint(stamp.revision)
	data, ok := f.WorkspaceMetadata(workspace)
	if !ok {
		t.Fatal("seeded workspace missing")
	}
	// These callback values are native only. Install the fixture directly into
	// the read source so SQL encoding cannot normalize them before the test.
	data.NextIssueNumber = 73
	data.Viewer.Via = &domain.ActorBot{ID: prefix + "actor", Type: "oauthApplication", Name: "Native actor"}
	install := func(data domain.Bootstrap) {
		t.Helper()
		source, err := captureMetadataLogicalSource(t.Context(), data, stamp)
		if err != nil {
			t.Fatal(err)
		}
		view.installMetadataLogicalSource(workspace, source)
	}
	install(data)
	for _, kind := range []string{"core", "documents", "projects", "initiatives", "cycles", "trash", "users", "members", "teamMembers", "departedMembers", "invitations"} {
		read, err := view.BeginResourceWindowRead(t.Context(), workspace, "", nil, kind)
		if err != nil {
			t.Fatal(kind, err)
		}
		defer read.Close()
		assertResourceWindowSeed(t, read, prefix, kind, revision)
		if read.Data.NextIssueNumber != 73 || read.Data.Viewer.Via == nil || read.Data.Viewer.Via.ID != prefix+"actor" || read.Data.Viewer.Via.Name != "Native actor" {
			t.Fatal("warm window lost or shared native actor attribution", kind, read.Data.Viewer.Via)
		}
		read.Data.Viewer.Via.Name = "caller replacement"
		read.Close()
		if view.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("native window leaked work")
		}
	}
	var workers sync.WaitGroup
	for range 3 {
		workers.Go(func() {
			read, err := view.BeginResourceWindowRead(t.Context(), workspace, "", nil, "documents")
			if err != nil {
				t.Error(err)
				return
			}
			defer read.Close()
			if len(read.Data.Documents) != 1 || read.Data.Documents[0].Title != "Document" || read.Data.NextIssueNumber != 73 {
				t.Error("concurrent native source choice changed")
			}
		})
	}
	workers.Wait()
	// Warm full sources retain occurrences and complete field nil shapes.
	doc := data.Documents[0]
	doc.Title = "Later duplicate"
	data.Documents = append(data.Documents, doc, domain.Document{ID: "", SlugID: "", Permissions: []domain.DocumentPermission{}})
	data.Users = nil
	install(data)
	read, err := view.BeginResourceWindowRead(t.Context(), workspace, "", nil, "documents")
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if read.Revision != revision || len(read.Data.Documents) != 3 || read.Data.Documents[0].Title != "Document" || read.Data.Documents[1].Title != "Later duplicate" || read.Data.Users != nil {
		t.Fatal("warm duplicate order/nil native directory changed")
	}
	read.Close()
	for _, test := range []struct {
		payload, id, title string
		valid              bool
	}{
		{`null`, "", "", true},
		{`{"ID":"first","id":null,"id":"last","TEAMIDS":["one"],"teamIds":null,"TITLE":"case","ignored":{"body":"unused"}}`, "last", "case", true},
		{payload: `{"id":"valid"} {"id":"trailing"}`},
		{payload: `{"title":42}`},
		{payload: `{"id":`},
		{},
	} {
		data.Trash = slices.Clone(data.Trash)
		data.Trash[0].Payload = json.RawMessage(test.payload)
		install(data)
		read, err := view.BeginResourceWindowRead(t.Context(), workspace, "", nil, "trash")
		if !test.valid {
			if read != nil || !errors.Is(err, ErrResourceAccessChanged) {
				t.Fatal("malformed trash payload outcome changed", test.payload, err)
			}
		} else {
			if err != nil || len(read.Data.Trash) != 2 || read.Revision != revision {
				t.Fatal("trash window missing", test.payload, err)
			}
			var header struct {
				ID, Title string
				TeamIDs   []string
			}
			raw := read.Data.Trash[0].Payload
			if err := json.Unmarshal(raw, &header); err != nil || header.ID != test.id || header.Title != test.title || header.TeamIDs != nil ||
				strings.Contains(string(raw), "ignored") || read.Data.Trash[0].Links != nil {
				t.Fatal("trash header or redaction changed", string(raw), err)
			}
			read.Close()
		}
		if view.MetadataWorkUsedForTesting() != 0 || view.WorkspaceMetadataDecodes() != 0 {
			t.Fatal("native payload output/failure leaked or hydrated")
		}
	}
}

func TestWindowBodyBoundAndCanonical(t *testing.T) {
	held := map[string]int{}
	auxiliary := map[string]uint64{}
	for _, size := range []int{1000, 10000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			f := journalScaleDatabase(t)
			workspace, prefix := f.data.Workspace.URLKey, idgen.New("sw121-size-")
			resourceWindowReadSeed(t, f, prefix, strings.Repeat("Excluded body. ", size))
			view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer view.releaseMetadataLogicalSources()
			revision, err := f.ResourceWindowRevision(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			for _, state := range []string{"warm", "reloaded", "canonical"} {
				if state == "reloaded" {
					if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
						t.Fatal(err)
					}
				}
				if err := view.RefreshInstalledMetadataViewForTesting(t.Context(), f.SQLiteStore, workspace); err != nil {
					t.Fatal(err)
				}
				if state == "canonical" {
					view.metadataResidency.mu.Lock()
					installed := view.metadataResidency.logical[workspace]
					delete(view.metadataResidency.logical, workspace)
					view.metadataResidency.mu.Unlock()
					installed.Release()
				}
				for _, kind := range []string{"core", "trash", "members"} {
					statements := 0
					read, err := view.BeginResourceWindowRead(WithSQLStatementObserver(t.Context(), func(string) { statements++ }), workspace, "", nil, kind)
					if err != nil {
						t.Fatal(state, kind, err)
					}
					defer read.Close()
					assertResourceWindowSeed(t, read, prefix, kind, revision)
					if (read.owner.source == nil) != (state == "canonical") {
						t.Fatal("window used the wrong source", state, kind)
					}
					key := state + "/" + kind
					if state != "canonical" {
						for _, field := range append([]string{"workspace", "viewer", "viewerRole"}, resourceWindowCoreFields...) {
							index, _, _ := metadataLogicalField(field)
							cost := read.owner.source.fields[index].cost
							name := key + "/" + field
							if size == 1000 {
								auxiliary[name] = cost
							} else if auxiliary[name] != cost {
								t.Fatal("selected auxiliary source differs across body sizes", name, cost, auxiliary[name])
							}
						}
					}
					work := view.MetadataWorkUsedForTesting()
					if size == 1000 {
						held[key] = work
					} else if held[key] != work {
						t.Fatal("10x excluded body growth changed admission", key, held[key], work)
					}
					t.Log("state/kind/body repetitions/admission/SQL", state, kind, size, work, statements)
					read.Close()
					if view.MetadataWorkUsedForTesting() != 0 || view.WorkspaceMetadataDecodes() != 0 {
						t.Fatal("window body-bound proof leaked or hydrated")
					}
				}
			}
		})
	}
}

func TestResourceWindowManifestDocumentScale(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.document_manifest", "", nil, func(data *domain.Bootstrap) error {
		teamID := data.Teams[0].ID
		for i := len(data.Teams); i < 402; i++ {
			id := fmt.Sprintf("directory-team-%04d", i)
			data.Teams = append(data.Teams, domain.Team{ID: id, Key: fmt.Sprintf("D%d", i), Name: id})
			data.TeamSettings[id] = domain.TeamSettings{TeamID: id, Access: "public"}
		}
		for i := range 3601 {
			id := fmt.Sprintf("directory-project-%04d", i)
			data.Projects = append(data.Projects, domain.Project{ID: id, SlugID: id, Name: id, TeamIDs: []string{teamID}, Summary: strings.Repeat("s", 1024)})
		}
		for i := range 78 {
			id := fmt.Sprintf("directory-document-%04d", i)
			data.Documents = append(data.Documents, domain.Document{ID: id, SlugID: id, Title: id, Creator: data.Viewer, TeamIDs: []string{teamID}})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	for _, name := range []string{"installed", "canonical"} {
		t.Run(name, func(t *testing.T) {
			if name == "canonical" {
				view.releaseMetadataLogicalSources()
			}
			userID := f.data.Viewer.ID
			if _, err := view.ResolveAccess(t.Context(), workspace, userID, nil); err != nil {
				t.Fatal("sync access", err)
			}
			read, err := view.beginResourceWindowRead(t.Context(), workspace, userID, nil, "core", true)
			if err != nil {
				t.Fatal("manifest core", err)
			}
			defer read.Close()
			if len(read.Data.Documents) != 78 || len(read.Data.Projects) != 3601 || len(read.Data.Teams) != 402 {
				t.Fatal("missing projected metadata", len(read.Data.Documents), len(read.Data.Projects), len(read.Data.Teams))
			}
			if read.Data.Projects[0].Summary != "" || read.Data.Projects[0].Name != "" {
				t.Fatal("manifest decoded project presentation fields")
			}
		})
	}
}

func TestWindowPermissionGolden(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	workspace, workspaceID, prefix := f.data.Workspace.URLKey, f.data.Workspace.ID, idgen.New("sw121-policy-")
	resourceWindowReadSeed(t, f, prefix, "Excluded")
	public, private, child := prefix+"public", prefix+"private", prefix+"child"
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.sw121_teams", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: public, Key: public}, domain.Team{ID: private, Key: private, Private: true}, domain.Team{ID: child, Key: child})
		data.TeamSettings[public] = domain.TeamSettings{TeamID: public, Access: "public"}
		data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
		data.TeamSettings[child] = domain.TeamSettings{TeamID: child, Access: "public", ParentTeamID: private}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	join := func(role string, teams []string) domain.User {
		t.Helper()
		user, token, err := f.Register(t.Context(), "SW121 "+role, idgen.New("sw121-user-")+"@example.test", "sw121-password")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := f.ErasePersonFromWorkspace(context.Background(), workspace, user.ID); err != nil {
				t.Error(err)
			}
			if err := f.EraseAccount(context.Background(), user.ID); err != nil {
				t.Error(err)
			}
		})
		if err := f.VerifyEmail(t.Context(), token); err != nil {
			t.Fatal(err)
		}
		invitation, err := f.Invite(t.Context(), workspaceID, f.data.Viewer.ID, user.Email, role, teams)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.AcceptInvitation(t.Context(), invitation.Token, user.ID); err != nil {
			t.Fatal(err)
		}
		return user
	}
	admin := join("admin", []string{private})
	member := join("member", []string{public})
	guest := join("guest", []string{public})
	inherited := join("member", []string{private})
	principals := []struct {
		name      string
		user      domain.User
		projects  []string
		documents []int
		trash     []int
	}{
		{"admin", admin, []string{"shared", "hidden", "child"}, []int{0, 1, 2}, []int{0, 1, 2}},
		{"admin-private-outsider", f.data.Viewer, []string{"shared"}, []int{0}, []int{0}},
		{"member-private-outsider", member, []string{"shared"}, []int{0}, nil},
		{"guest-explicit-grant", guest, []string{"shared"}, []int{0, 1, 2}, nil},
		{"sub-team-inheritance", inherited, []string{"shared", "hidden", "child"}, []int{0, 1, 2}, nil},
	}
	keys := map[string][]domain.APIKey{}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.sw121_policy", "", nil, func(data *domain.Bootstrap) error {
		at := time.Date(2026, 11, 15, 12, 13, 14, 15, time.UTC)
		for _, principal := range principals {
			data.UserSettings[principal.user.ID] = defaultUserSettings(principal.user.ID)
			for _, restriction := range []string{"all", "empty", "set"} {
				id := idgen.New("sw121-key-")
				key := domain.APIKey{ID: id, CreatorID: principal.user.ID, SecretHash: fmt.Sprintf("%x", sha256.Sum256([]byte(id))), Scopes: []string{"read"}, TeamRestriction: "all", CreatedAt: at}
				if restriction != "all" {
					key.TeamRestriction, key.TeamIDs = "selected", []string{}
				}
				if restriction == "set" {
					key.TeamIDs = []string{public}
				}
				keys[principal.user.ID] = append(keys[principal.user.ID], key)
				data.APIKeys = append(data.APIKeys, key)
			}
		}
		data.Projects = []domain.Project{
			{ID: prefix + "shared", Name: "Shared", SlugID: prefix + "current", PreviousSlugIDs: []string{prefix + "old"}, TeamIDs: []string{public, private},
				DependencyIDs: []string{prefix + "hidden"}, IssueCount: 97, Creator: &admin, Lead: &admin},
			{ID: prefix + "hidden", Name: "Hidden", TeamIDs: []string{private}, Creator: &admin},
			{ID: prefix + "child", Name: "Child", TeamIDs: []string{child}},
		}
		data.Initiatives = []domain.Initiative{{ID: prefix + "initiative", Name: "Initiative", Creator: admin, ProjectIDs: []string{prefix + "shared", prefix + "hidden"}, CreatedAt: at}}
		data.Documents, data.Trash = nil, nil
		for i, team := range []string{public, private, child} {
			doc := domain.Document{ID: fmt.Sprint(prefix, "doc-", i), SlugID: fmt.Sprint(prefix, "current-", i), PreviousSlugIDs: []string{fmt.Sprint(prefix, "old-", i)},
				Title: "Document", Creator: admin, TeamIDs: []string{team}, ProjectIDs: []string{prefix + "shared", prefix + "hidden"}, Content: "Excluded", CreatedAt: at,
				Permissions: []domain.DocumentPermission{{ID: fmt.Sprint(prefix, "grant-", i), SubjectType: "user", SubjectID: guest.ID, Role: "viewer"}}}
			data.Documents = append(data.Documents, doc)
			payload, err := json.Marshal(doc)
			if err != nil {
				return err
			}
			data.Trash = append(data.Trash, domain.TrashEntry{ID: fmt.Sprint(prefix, "trash-", i), ResourceType: "document", ResourceID: doc.ID, Title: doc.Title,
				TeamIDs: doc.TeamIDs, Payload: payload, DeletedBy: admin, DeletedAt: at, ExpiresAt: at.AddDate(0, 0, 30)})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Close()
	// A selected view whose installation is marked behind must read SQL.
	canonical, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer canonical.releaseMetadataLogicalSources()
	canonical.metadataResidency.mu.Lock()
	installed := canonical.metadataResidency.logical[workspace]
	delete(canonical.metadataResidency.logical, workspace)
	canonical.metadataResidency.mu.Unlock()
	installed.Release()
	revision, err := f.ResourceWindowRevision(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range []struct {
		name string
		repo *SQLiteStore
	}{{"warm", f.SQLiteStore}, {"reloaded", reloaded}, {"canonical", canonical}} {
		for _, principal := range principals {
			credentials := []*domain.APIKey{nil}
			for i := range keys[principal.user.ID] {
				credentials = append(credentials, &keys[principal.user.ID][i])
			}
			for i, key := range credentials {
				t.Run(fmt.Sprint(profile.name, "/", principal.name, "/", i), func(t *testing.T) {
					read, err := profile.repo.BeginResourceWindowRead(t.Context(), workspace, principal.user.ID, key, "trash")
					if err != nil {
						t.Fatal(err)
					}
					defer read.Close()
					if read.Revision != revision || read.Data.Viewer.ID != principal.user.ID || read.Data.Workspace.ID != workspaceID {
						t.Fatal("window identity or revision changed", read.Revision, read.Data.Viewer.ID, read.Data.Workspace.ID)
					}
					var projects []string
					for _, project := range read.Data.Projects {
						projects = append(projects, strings.TrimPrefix(project.ID, prefix))
						if project.Description != "" || len(project.Comments) != 0 {
							t.Fatal("project window includes detail content", project.ID)
						}
					}
					if !slices.Equal(projects, principal.projects) {
						t.Fatal("visible projects in order", projects, "want", principal.projects)
					}
					core, err := profile.repo.beginResourceWindowRead(t.Context(), workspace, principal.user.ID, key, "core", true)
					if err != nil {
						t.Fatal(err)
					}
					defer core.Close()
					want := read.Data
					got := core.Data
					for _, output := range []*domain.Bootstrap{&want, &got} {
						output.Projects, output.Trash = nil, nil
						if profile.name == "canonical" {
							// SQL hydration normalizes unstored defaults using the current time.
							for index := range output.CustomerStatuses {
								output.CustomerStatuses[index].CreatedAt, output.CustomerStatuses[index].UpdatedAt = time.Time{}, time.Time{}
							}
							for id, preferences := range output.NotificationPreferences {
								preferences.UpdatedAt = time.Time{}
								output.NotificationPreferences[id] = preferences
							}
							for id, settings := range output.UserSettings {
								settings.UpdatedAt = time.Time{}
								output.UserSettings[id] = settings
							}
						}
					}
					gotFields, wantFields := reflect.ValueOf(got), reflect.ValueOf(want)
					for field := range gotFields.NumField() {
						if !reflect.DeepEqual(gotFields.Field(field).Interface(), wantFields.Field(field).Interface()) {
							t.Errorf("manifest projection differs in %s", gotFields.Type().Field(field).Name)
						}
					}
					if len(read.Data.Projects) != len(core.Data.Projects) {
						t.Fatal("manifest project count differs from the directory")
					}
					for index, project := range core.Data.Projects {
						if full := read.Data.Projects[index]; project.ID != full.ID || !slices.Equal(project.TeamIDs, full.TeamIDs) {
							t.Fatal("manifest project visibility differs from the directory", project.ID)
						}
					}
					core.Close()
					assertRows := func(kind string, ids []string, want []int) {
						t.Helper()
						expected := make([]string, len(want))
						for index, value := range want {
							prefixKind := kind
							if kind == "documents" {
								prefixKind = "doc"
							}
							expected[index] = fmt.Sprintf("%s%s-%d", prefix, prefixKind, value)
						}
						if !slices.Equal(ids, expected) {
							t.Fatal(kind, "visible rows in order", ids, "want", expected)
						}
					}
					var documents, trash []string
					for _, doc := range read.Data.Documents {
						documents = append(documents, doc.ID)
						if doc.Content != "" || len(doc.Revisions) != 0 {
							t.Fatal("document window includes detail content", doc.ID)
						}
					}
					for _, entry := range read.Data.Trash {
						trash = append(trash, entry.ID)
						if entry.Links != nil || strings.Contains(string(entry.Payload), "Excluded") {
							t.Fatal("trash window includes restore payload", entry.ID)
						}
					}
					assertRows("documents", documents, principal.documents)
					assertRows("trash", trash, principal.trash)
					read.Close()
					if profile.repo.MetadataWorkUsedForTesting() != 0 {
						t.Fatal("M window leaked work")
					}
				})
			}
		}
	}
	before, err := f.ResolveAccess(t.Context(), workspace, inherited.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	boundedBefore, err := reloaded.ResolveAccess(t.Context(), workspace, inherited.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.ValidateAccess(t.Context(), before); err != nil {
		t.Fatal(err)
	}
	if err := reloaded.ValidateAccess(t.Context(), boundedBefore); err != nil {
		t.Fatal(err)
	}
	if err := f.SetTeamMembership(t.Context(), workspaceID, private, inherited.ID, "member", false); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"queued", "replayed"} {
		if !errors.Is(f.ValidateAccess(t.Context(), before), ErrAuthForbidden) || !errors.Is(reloaded.ValidateAccess(t.Context(), boundedBefore), ErrAuthForbidden) {
			t.Fatal("revoked queued/replayed authority survived", phase)
		}
	}
	other, err := f.CreateWorkspace(ContextWithActor(t.Context(), f.data.Viewer), "SW121 other", idgen.New("sw121-other-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.DeleteWorkspace(context.Background(), other.Workspace.URLKey); err != nil {
			t.Error(err)
		}
	})
	otherView, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), other.Workspace.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	defer otherView.releaseMetadataLogicalSources()
	read, newErr := otherView.BeginResourceWindowRead(t.Context(), other.Workspace.URLKey, member.ID, nil, "members")
	if read != nil || !errors.Is(newErr, ErrAuthForbidden) {
		t.Fatal("cross-workspace principal changed", newErr)
	}
	if reloaded.MetadataWorkUsedForTesting() != 0 || otherView.MetadataWorkUsedForTesting() != 0 || reloaded.WorkspaceMetadataDecodes() != 0 {
		t.Fatal("M/cross-workspace window leaked or hydrated")
	}
}

func TestResourceWindowViewerThreadAdmission(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, viewer := f.data.Workspace.URLKey, f.data.Viewer.ID
	selected := domain.ThreadSubscription{ID: "window-viewer-thread", UserID: viewer, IssueID: "document", CommentID: "root", State: "muted"}
	var baseline [2]uint64
	for _, count := range []int{0, 4800} {
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "resource_window.thread_fixture", "", nil, func(data *domain.Bootstrap) error {
			data.ThreadSubscriptions = []domain.ThreadSubscription{selected}
			for i := range count {
				data.ThreadSubscriptions = append(data.ThreadSubscriptions, domain.ThreadSubscription{
					ID: fmt.Sprint("window-other-thread-", i), UserID: "another-member", IssueID: "another-issue", CommentID: fmt.Sprint(i), State: "subscribed",
				})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer view.releaseMetadataLogicalSources()
		for i, canonical := range []bool{false, true} {
			if canonical {
				view.releaseMetadataLogicalSources()
			}
			read, err := view.BeginResourceWindowRead(t.Context(), workspace, viewer, nil, "core")
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			if (read.owner.source == nil) != canonical || !reflect.DeepEqual(read.Data.ThreadSubscriptions, []domain.ThreadSubscription{selected}) {
				t.Fatalf("wrong source or viewer thread selection (canonical=%v, unrelated=%d)", canonical, count)
			}
			if count == 0 {
				baseline[i] = read.work
			} else if read.work != baseline[i] {
				t.Fatalf("unrelated thread subscriptions changed admission (canonical=%v): %d to %d", canonical, baseline[i], read.work)
			}
			read.Close()
			if view.MetadataWorkUsedForTesting() != 0 {
				t.Fatal("window leaked work")
			}
		}
	}
}

func TestWindowCancellationBudgetAndRevision(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, prefix := f.data.Workspace.URLKey, idgen.New("sw121-budget-")
	resourceWindowReadSeed(t, f, prefix, "Excluded")
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if read, err := view.BeginResourceWindowRead(ctx, workspace, "", nil, "trash"); read != nil || !errors.Is(err, context.Canceled) {
		t.Fatal("canceled window escaped", err)
	}
	budget, limit := view.metadataResidency.work, view.metadataResidency.work.limit
	budget.limit = 1
	read, err := view.BeginResourceWindowRead(t.Context(), workspace, "", nil, "trash")
	budget.limit = limit
	if read != nil || !errors.Is(err, ErrMetadataWorkBudget) || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("unadmitted window escaped or leaked", err)
	}
	ctx, cancel = context.WithCancel(t.Context())
	read, err = view.BeginResourceWindowRead(ctx, workspace, "", nil, "trash")
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if len(read.Data.Trash) == 0 || view.MetadataWorkUsedForTesting() == 0 {
		t.Fatal("cancel prematurely released owned window")
	}
	read.Close()
	revision, err := view.ResourceWindowRevision(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	changed := false
	stamps := 0
	ctx = WithSQLStatementObserver(t.Context(), func(query string) {
		if !strings.HasPrefix(query, "SELECT "+metadataStampColumns) {
			return
		}
		stamps++
		if stamps == 2 {
			changed = true
			if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind=?`, workspace, cacheKindMetadata); err != nil {
				t.Error(err)
			}
		}
	})
	read, err = view.BeginResourceWindowRead(ctx, workspace, "", nil, "core")
	if err != nil {
		t.Fatal(err)
	}
	if !changed || read.Revision != revision {
		t.Errorf("window did not retain its snapshot revision %s after %d checks: %s", revision, stamps, read.Revision)
	}
	read.Close()
	if view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("closing the window left reserved work")
	}
	for _, kind := range []string{"invalid", ""} {
		read, err := view.BeginResourceWindowRead(t.Context(), workspace, "", nil, kind)
		if read != nil || !errors.Is(err, ErrMetadataRecordQuery) {
			t.Fatal("invalid kind changed", kind, err)
		}
	}
	if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.sw121_large_aux", "", nil, func(data *domain.Bootstrap) error {
		data.Settings[prefix+"selected"] = strings.Repeat("Selected auxiliary field. ", 150000)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := view.RefreshInstalledMetadataViewForTesting(t.Context(), f.SQLiteStore, workspace); err != nil {
		t.Fatal(err)
	}
	read, err = view.BeginResourceWindowRead(t.Context(), workspace, "", nil, "core")
	if read != nil || !errors.Is(err, ErrMetadataWorkBudget) || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("oversized complete auxiliary graph escaped or leaked", err)
	}
	if view.MetadataWorkUsedForTesting() != 0 || view.WorkspaceMetadataDecodes() != 0 {
		t.Fatal("failure paths retained work or hydrated metadata")
	}
}

func TestWindowCanonicalKeyTransferGuard(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect != "sqlite" {
		t.Skip("PostgreSQL/MySQL enforce the 191-character/byte key schema before this oversized-key witness")
	}
	workspace, prefix := f.data.Workspace.URLKey, idgen.New("sw121-key-")
	resourceWindowReadSeed(t, f, prefix, "Excluded")
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	key := strings.Repeat("oversized", resourceWindowKeyBytes)
	if _, err := f.db.ExecContext(t.Context(), `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?)`, workspace, "documents", key, 9999, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := f.db.ExecContext(context.Background(), `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`, workspace, "documents", key); err != nil {
			t.Error(err)
		}
	})
	f.mu.Lock()
	f.forgetCopyRevisionLocked(workspace)
	f.mu.Unlock()
	if err := view.RefreshInstalledMetadataViewForTesting(t.Context(), f.SQLiteStore, workspace); err != nil {
		t.Fatal(err)
	}
	guarded := false
	ctx := WithSQLStatementObserver(t.Context(), func(query string) {
		if strings.Contains(query, "CASE WHEN LENGTH(record_key)<=") {
			guarded = true
		}
	})
	read, err := view.BeginResourceWindowRead(ctx, workspace, "", nil, "documents")
	if read != nil || !errors.Is(err, ErrMetadataWorkBudget) || !guarded || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("oversized canonical key crossed SQL transfer guard or leaked", guarded, err)
	}
}

func TestResourceWindowTrashInstalledReadError(t *testing.T) {
	const raw = `{"id":"doc","title":"Title"}`
	failure := errors.New("installed header read failed")
	for _, cause := range []error{failure, io.ErrUnexpectedEOF} {
		input := &jsonStringSourceInput{input: strings.NewReader(raw)}
		// Allow the initial scan and fail the subsequent field read.
		input.before = func() { input.err = cause }
		r := &ResourceWindowRead{owner: &ResourceRead{store: &SQLiteStore{metadataResidency: newMetadataResidency()}}}
		_, err := r.readTrashPayload(t.Context(), input, 0, int64(len(raw)), true)
		r.Close()
		if input.reads < 2 || !errors.Is(err, cause) || errors.Is(err, ErrResourceAccessChanged) {
			t.Errorf("after %d reads got %v, want %v", input.reads, err, cause)
		}
	}
}
