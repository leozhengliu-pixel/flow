package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func scaleHotPulseWireEqual(t *testing.T, got, want any) {
	t.Helper()
	actual, actualErr := json.Marshal(got)
	expected, expectedErr := json.Marshal(want)
	if (actualErr == nil) != (expectedErr == nil) || !bytes.Equal(actual, expected) {
		t.Fatalf("Pulse wire bytes/error changed: actual=%s expected=%s errors=%v/%v", actual, expected, actualErr, expectedErr)
	}
	if actualErr != nil && actualErr.Error() != expectedErr.Error() {
		t.Fatal("Pulse wire encoding error changed", actualErr, expectedErr)
	}
}

func scaleHotPulseCompactIndexEqual(got, want []*PulseFeedEntry) bool {
	if len(got) != len(want) {
		return false
	}
	for index, entry := range got {
		expected := *want[index]
		expected.Search = ""
		if entry.Search != "" || !reflect.DeepEqual(*entry, expected) {
			return false
		}
	}
	return true
}

func TestScaleHotPulseGroupNativeOwnership(t *testing.T) {
	now := time.Date(2026, 11, 14, 1, 2, 3, 4, time.UTC)
	user := domain.User{ID: "user", Name: "Native", DisplayName: "Native Person", Email: "native@example.test"}
	data := domain.Bootstrap{
		Workspace:    domain.Workspace{ID: "workspace", URLKey: "logical"},
		Projects:     []domain.Project{{ID: "p\x00id", Name: "Native", Lead: &user, TeamIDs: []string{"private"}, Description: strings.Repeat("skipped ", 300000)}, {ID: "p\x00id", Name: "Duplicate"}},
		Initiatives:  []domain.Initiative{{ID: "initiative", ProjectIDs: []string{"p\x00id"}, Owner: &user}},
		Teams:        []domain.Team{{ID: "private", Private: true}},
		TeamSettings: map[string]domain.TeamSettings{"private": {ParentTeamID: "parent", Access: "private", AgentGuidance: strings.Repeat("skipped ", 300000)}},
		UserSettings: map[string]domain.UserSettings{"user": {FeedLastSeenTime: "1730000000000", AgentInstructions: strings.Repeat("skipped ", 300000)}},
		Users:        []domain.User{user},
		ProjectUpdates: map[string][]domain.ProjectUpdate{"p\x00id": {
			{ID: "first", Body: "Hello @NativePerson", CreatedAt: now, User: user, Comments: []domain.Comment{{ID: "comment", Body: strings.Repeat("complete comment ", 50000)}}, Reactions: map[string][]string{"like": {"one", "two"}}, Snapshot: &domain.PulseSnapshot{Status: "original"}},
			{ID: "second", Body: "Body", CreatedAt: now.Add(-time.Hour), User: user, BodyData: map[string]any{"type": "userMention", "id": "user"}},
		}},
		InitiativeUpdates: map[string][]domain.InitiativeUpdate{"initiative": {{ID: "initiative-update", Body: "Initiative", User: user, CreatedAt: now.Add(-time.Minute)}}},
	}
	literal := &SQLiteStore{workspaces: map[string]domain.Bootstrap{"physical": data}, lastWorkspaceKey: "physical"}
	view := scaleHotLogoStore(t, literal.workspaces)
	view.lastWorkspaceKey = "physical"
	want, _ := literal.PulseFeed("")
	read, found, err := view.BeginPulseRead(t.Context(), "", true)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	if !scaleHotPulseCompactIndexEqual(read.Snapshot.Recent, want.Recent) || !scaleHotPulseCompactIndexEqual(read.Snapshot.Popular, want.Popular) {
		t.Fatal("native ordered index, mentions, author or engagement changed")
	}
	if read.Snapshot.ProjectUpdates != nil || read.Snapshot.InitiativeUpdates != nil || read.Snapshot.Projects[0].Description != "" {
		t.Fatal("source read retained full details")
	}
	if err := read.LoadUserSettings(t.Context(), "user"); err != nil || read.Snapshot.UserSettings["user"].FeedLastSeenTime != data.UserSettings["user"].FeedLastSeenTime {
		t.Fatal("last-seen installed point changed", err)
	}
	if err := read.LoadUpdates(t.Context(), "project", "p\x00id", []string{"first"}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(read.Snapshot.ProjectUpdates["p\x00id"], data.ProjectUpdates["p\x00id"][:1]) {
		t.Fatal("selected detail lost comments, reactions, body or snapshot")
	}
	previous, err := read.LoadLatestSnapshot(t.Context(), "project", "p\x00id")
	if err != nil || !reflect.DeepEqual(previous, data.ProjectUpdates["p\x00id"][0].Snapshot) {
		t.Fatal("composer snapshot changed", err)
	}
	if err := read.LoadSource(t.Context(), "project", "p\x00id"); err != nil || !reflect.DeepEqual(read.Snapshot.Projects, data.Projects) {
		t.Fatal("full aggregate lost duplicate/order/native detail", err)
	}
	if view.metadataResidency.work.used == 0 {
		t.Fatal("output released before encoding/use")
	}
	read.Snapshot.ProjectUpdates["p\x00id"][0].Comments[0].Body = "changed"
	read.Snapshot.Projects[0].Lead.Name = "changed"
	read.Close()
	read.Close()
	if read.Snapshot != nil || view.metadataResidency.work.used != 0 {
		t.Fatal("close did not release owned state")
	}
	again, _, err := view.BeginPulseRead(t.Context(), "physical", false)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if err := again.LoadUpdates(t.Context(), "project", "p\x00id", nil); err != nil ||
		!reflect.DeepEqual(again.Snapshot.ProjectUpdates["p\x00id"], data.ProjectUpdates["p\x00id"]) {
		t.Fatal("caller modified installed data or full history was truncated", err)
	}
	before := view.metadataResidency.work.used
	count := 0
	if err := again.VisitUpdates(t.Context(), "project", "p\x00id", func(value any) error {
		update := value.(domain.ProjectUpdate)
		if !reflect.DeepEqual(update, data.ProjectUpdates["p\x00id"][count]) || view.metadataResidency.work.used <= before {
			t.Fatal("streamed detail changed or was not charged during use")
		}
		count++
		return nil
	}); err != nil || count != 2 || view.metadataResidency.work.used != before {
		t.Fatal("streaming retained decoded bodies", count, err)
	}
	page, _, err := view.BeginPulseRead(t.Context(), "physical", false)
	if err != nil {
		t.Fatal(err)
	}
	defer page.Close()
	total, err := page.LoadUpdatePage(t.Context(), "project", "p\x00id", 1, 1)
	if err != nil || total != 2 || !reflect.DeepEqual(page.Snapshot.ProjectUpdates["p\x00id"], data.ProjectUpdates["p\x00id"][1:]) {
		t.Fatal("native page lost count/order or decoded other details", total, err)
	}
}

func TestScaleHotPulseGroupBoundsAndInstalledGeneration(t *testing.T) {
	data := domain.Bootstrap{Workspace: domain.Workspace{URLKey: "logical"}, Projects: []domain.Project{{ID: "p"}},
		ProjectUpdates: map[string][]domain.ProjectUpdate{"p": {{ID: "old", Body: "original"}}}}
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"physical": data})
	read, found, err := view.BeginPulseRead(t.Context(), "physical", false)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	limit, held := view.metadataResidency.work.limit, view.metadataResidency.work.used
	view.metadataResidency.work.limit = held + 1
	if err := read.LoadUpdates(t.Context(), "project", "p", nil); !errors.Is(err, ErrMetadataWorkBudget) || view.metadataResidency.work.used != held {
		t.Fatal("detail quota error leaked work or returned a partial update", err)
	}
	view.metadataResidency.work.limit = limit
	data.ProjectUpdates = map[string][]domain.ProjectUpdate{"p": {{ID: "new", Body: "new"}}}
	source, err := captureMetadataLogicalSource(t.Context(), data, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	view.installMetadataLogicalSource("physical", source)
	if err := read.LoadUpdates(t.Context(), "project", "p", nil); err != nil || read.Snapshot.ProjectUpdates["p"][0].ID != "old" {
		t.Fatal("read followed a new installed generation", err)
	}
	read.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := view.BeginPulseRead(ctx, "physical", true); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation lost", err)
	}
	limit = view.metadataResidency.work.limit
	view.metadataResidency.work.limit = 1
	if _, found, err := view.BeginPulseRead(t.Context(), "physical", true); !found || !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatal("quota became a missing workspace", found, err)
	}
	if view.metadataResidency.work.used != 0 {
		t.Fatal("quota error leaked work")
	}
	view.metadataResidency.work.limit = limit
	if _, found, err := view.BeginPulseRead(t.Context(), "logical", true); err != nil || found {
		t.Fatal("logical alias substituted for physical installed key", found, err)
	}
	if view.WorkspaceMetadataDecodes() != 0 {
		t.Fatal("pulse decoded complete metadata")
	}
}

func TestScaleHotPulseUnreadEmptySkipsSources(t *testing.T) {
	empty := domain.Bootstrap{
		Workspace:         domain.Workspace{ID: "workspace", URLKey: "physical"},
		WorkspaceSettings: domain.WorkspaceSettings{FeatureFlags: map[string]bool{"pulse": true}},
		ProjectUpdates:    map[string][]domain.ProjectUpdate{"empty": {}},
		InitiativeUpdates: map[string][]domain.InitiativeUpdate{"empty": nil},
	}
	large := empty
	for i := range 200 {
		large.Projects = append(large.Projects, domain.Project{ID: fmt.Sprintf("project-%d", i)})
		large.Initiatives = append(large.Initiatives, domain.Initiative{ID: fmt.Sprintf("initiative-%d", i)})
	}
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"small": empty, "large": large})
	var held int
	for _, key := range []string{"small", "large"} {
		read, found, err := view.BeginPulseUnreadRead(t.Context(), key)
		if err != nil || !found {
			t.Fatal(key, found, err)
		}
		defer read.Close()
		if _, err := read.LoadFeedPage(t.Context(), "", nil, time.Time{}, "viewer"); err != nil {
			t.Fatal(err)
		}
		snapshot := read.Snapshot
		if snapshot.Workspace.ID != empty.Workspace.ID || !snapshot.WorkspaceSettings.FeatureFlags["pulse"] {
			t.Fatal("empty unread read lost workspace identity or feature settings")
		}
		if len(snapshot.Projects) != 0 || len(snapshot.Initiatives) != 0 || len(snapshot.Recent) != 0 {
			t.Fatal("empty unread read opened source records")
		}
		current := view.metadataResidency.work.used
		if key == "small" {
			held = current
		} else if current != held {
			t.Fatalf("source directory size changed unread admission: small=%d large=%d", held, current)
		}
		read.Close()
		if view.metadataResidency.work.used != 0 {
			t.Fatal("empty unread read leaked work admission")
		}
	}
}

func TestScaleHotPulseUnreadSkipsOldAndOwnUpdates(t *testing.T) {
	now := time.Now().UTC()
	viewer := domain.User{ID: "viewer", Username: "viewer"}
	large := strings.Repeat("ignored ", 1<<17)
	data := domain.Bootstrap{
		Workspace: domain.Workspace{ID: "workspace", URLKey: "physical"},
		Users:     []domain.User{viewer},
		Projects:  []domain.Project{{ID: "project", TeamIDs: []string{"team"}}},
		ProjectUpdates: map[string][]domain.ProjectUpdate{"project": {
			{ID: "old", CreatedAt: now.Add(-2 * time.Hour), Body: large},
			{ID: "own", CreatedAt: now.Add(time.Minute), Body: large, User: viewer},
		}},
		Initiatives: []domain.Initiative{{ID: "initiative", ProjectIDs: []string{"project"}}},
		InitiativeUpdates: map[string][]domain.InitiativeUpdate{"initiative": {
			{ID: "mention", CreatedAt: now.Add(-time.Hour), Body: "Hello @viewer"},
		}},
	}
	for index := range 600 {
		data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("other-%d", index), Name: "Other project"})
	}
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"physical": data})
	ctx := t.Context()
	read, found, err := view.BeginPulseUnreadRead(ctx, "physical")
	if err != nil || !found {
		t.Fatal(found, err)
	}
	t.Cleanup(read.Close)
	limit := view.metadataResidency.work.limit
	view.metadataResidency.work.limit = 512 << 10
	if _, err := read.LoadFeedPage(ctx, "", nil, now.Add(-time.Hour), viewer.ID); err != nil {
		t.Fatal(err)
	}
	if len(read.Snapshot.Projects) != 0 || len(read.Snapshot.Recent) != 0 {
		t.Fatal("unread read projected sources without candidates")
	}
	read.Close()
	view.metadataResidency.work.limit = limit
	read, _, err = view.BeginPulseUnreadRead(ctx, "physical")
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if _, err := read.LoadFeedPage(ctx, "", nil, now.Add(-90*time.Minute), viewer.ID); err != nil {
		t.Fatal(err)
	}
	entries := read.Snapshot.Recent
	if len(entries) != 1 || entries[0].ItemID() != "initiative:mention" || entries[0].Mentions != nil {
		t.Fatalf("unread candidates before mention lookup = %+v", entries)
	}
	if err := read.LoadMentions(ctx, entries[0]); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(entries[0].Mentions, []string{viewer.ID}) {
		t.Fatalf("unread mentions = %v", entries[0].Mentions)
	}
	if read.Snapshot.Popular != nil || !slices.Equal(read.Snapshot.Projects[0].TeamIDs, []string{"team"}) ||
		!slices.Equal(read.Snapshot.Initiatives[0].ProjectIDs, []string{"project"}) {
		t.Fatal("unread read lost policy fields or retained a popular index")
	}
	read.Close()
	if view.metadataResidency.work.used != 0 {
		t.Fatal("unread read leaked work")
	}
}

func TestScaleHotPulseGroupScheduleProjection(t *testing.T) {
	cursor := time.Date(2026, 11, 14, 1, 0, 0, 0, time.UTC)
	data := domain.Bootstrap{Workspace: domain.Workspace{URLKey: "logical"},
		Settings:     map[string]any{"pulseDeliveryCursors": map[string]time.Time{"user": cursor}, "unrelated": strings.Repeat("skipped ", 500000)},
		UserSettings: map[string]domain.UserSettings{"user": {UserID: "different", PulseSchedule: "weekly", Timezone: "Asia/Tokyo", AgentInstructions: strings.Repeat("skipped ", 500000)}},
		TeamSettings: map[string]domain.TeamSettings{"team": {Timezone: "Europe/London", AgentGuidance: strings.Repeat("skipped ", 500000)}},
		Projects:     []domain.Project{{ID: "p", Description: strings.Repeat("skipped ", 500000)}},
	}
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"physical": data})
	read, found, err := view.BeginPulseScheduleRead(t.Context(), "physical")
	if err != nil || !found {
		t.Fatal(found, err)
	}
	defer read.Close()
	if len(read.Snapshot.UserSettings) != 0 || len(read.Snapshot.Projects) != 0 {
		t.Fatal("scheduler feature probe loaded unrelated collections")
	}
	if err := read.LoadSchedule(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(read.Snapshot.Settings["pulseDeliveryCursors"], data.Settings["pulseDeliveryCursors"]) ||
		read.Snapshot.UserSettings["user"].PulseSchedule != "weekly" ||
		read.Snapshot.UserSettings["user"].Timezone != "Asia/Tokyo" ||
		read.Snapshot.TeamSettings["team"].Timezone != "Europe/London" ||
		read.Snapshot.UserSettings["user"].AgentInstructions != "" || len(read.Snapshot.Projects) != 0 {
		t.Fatal("scheduler scalar/native cursor projection changed")
	}
	held := view.metadataResidency.work.used
	if held > 512<<10 {
		t.Fatal("ignored scheduler bodies affected held work", held)
	}
	read.Close()
	settings := data.UserSettings["user"]
	settings.AgentInstructions = strings.Repeat("skipped ", 50000)
	data.UserSettings["user"] = settings
	teamSettings := data.TeamSettings["team"]
	teamSettings.AgentGuidance = strings.Repeat("skipped ", 50000)
	data.TeamSettings["team"] = teamSettings
	data.Settings["unrelated"] = strings.Repeat("skipped ", 50000)
	data.Projects[0].Description = strings.Repeat("skipped ", 50000)
	small := scaleHotLogoStore(t, map[string]domain.Bootstrap{"physical": data})
	smallRead, _, err := small.BeginPulseScheduleRead(t.Context(), "physical")
	if err != nil {
		t.Fatal(err)
	}
	defer smallRead.Close()
	if err := smallRead.LoadSchedule(t.Context()); err != nil || small.metadataResidency.work.used != held {
		t.Fatal("10x unrelated body scaling changed scheduling work", err, small.metadataResidency.work.used, held)
	}
	t.Logf("scheduler ignored-body 1x/10x held_work=%d/%d", small.metadataResidency.work.used, held)
}

func TestScaleHotPulseGroupWarmReload(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, id := f.data.Workspace.URLKey, idgen.New("pulse-group-")
	var update domain.ProjectUpdate
	if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(t.Context(), "workspace fixture"), "projects", "projectUpdates", "userSettings"), workspace, "scale_p21.pulse_group_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: id, Name: "Owned", Description: strings.Repeat("unrelated ", 300000)})
		update = domain.ProjectUpdate{ID: id + "-update", ProjectID: id, User: data.Viewer, Body: "Full body", Comments: []domain.Comment{{ID: "comment", Body: "Full comment"}}, Reactions: map[string][]string{"like": {data.Viewer.ID}}, CreatedAt: time.Date(2026, 11, 14, 1, 0, 0, 0, time.UTC)}
		data.ProjectUpdates[id] = []domain.ProjectUpdate{update}
		settings := data.UserSettings[data.Viewer.ID]
		settings.FeedLastSeenTime = "1730000000000"
		data.UserSettings[data.Viewer.ID] = settings
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	expected := []*PulseFeedEntry{{Kind: "project", SourceID: id, UpdateID: update.ID, CreatedAt: update.CreatedAt,
		AuthorID: update.User.ID, Comments: 1, Reactions: 1, Score: PulsePopularScore(1, 1, update.CreatedAt), Mentions: []string{}}}
	for _, reload := range []bool{false, true} {
		if reload {
			reloadFromRows(t, f.SQLiteStore, workspace)
		}
		view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		read, found, err := view.BeginPulseRead(t.Context(), workspace, true)
		if err != nil || !found {
			t.Fatal(found, err)
		}
		if !reflect.DeepEqual(read.Snapshot.Recent, expected) || !reflect.DeepEqual(read.Snapshot.Popular, expected) {
			t.Fatal("warm/reloaded index differs", reload)
		}
		if err := read.LoadUpdates(t.Context(), "project", id, nil); err != nil {
			t.Fatal("warm/reloaded update missing", reload, err)
		}
		scaleHotPulseWireEqual(t, read.Snapshot.ProjectUpdates[id], []domain.ProjectUpdate{update})
		if err := read.LoadUserSettings(t.Context(), update.User.ID); err != nil || read.Snapshot.UserSettings[update.User.ID].FeedLastSeenTime != "1730000000000" {
			t.Fatal("warm/reloaded last seen differs", reload, err)
		}
		read.Close()
		if view.metadataResidency.work.used != 0 || view.WorkspaceMetadataDecodes() != 0 {
			t.Fatal("persistent pulse leaked work or decoded full metadata")
		}
		view.releaseMetadataLogicalSources()
	}
}

func TestScaleHotPulseGroupUpdateBodyScaling(t *testing.T) {
	var held, summaryHeld int
	for _, repeat := range []int{32768, 327680} {
		body := "@mention " + strings.Repeat("padding ", repeat) + "FinalΣ"
		user := domain.User{ID: "person", Username: "mention", Name: "Author\xffName", DisplayName: "DisplayΣ"}
		data := domain.Bootstrap{
			Workspace:         domain.Workspace{ID: "workspace", URLKey: "logical"},
			Projects:          []domain.Project{{ID: "project", Name: "Source"}},
			Initiatives:       []domain.Initiative{{ID: "initiative", Name: "Initiative"}},
			Users:             []domain.User{user},
			ProjectUpdates:    map[string][]domain.ProjectUpdate{},
			InitiativeUpdates: map[string][]domain.InitiativeUpdate{},
		}
		for index := range 12 {
			at := time.Date(2026, 11, 14, 1, index, 0, 0, time.UTC)
			bodyData := map[string]any{"type": "doc", "text": body, "content": []any{map[string]any{"type": "userMention", "id": user.ID}}}
			if index%2 == 0 {
				data.ProjectUpdates["project"] = append(data.ProjectUpdates["project"], domain.ProjectUpdate{
					ID: fmt.Sprintf("project-%02d", index), ProjectID: "project", Body: body, BodyData: bodyData, User: user, CreatedAt: at,
				})
			} else {
				data.InitiativeUpdates["initiative"] = append(data.InitiativeUpdates["initiative"], domain.InitiativeUpdate{
					ID: fmt.Sprintf("initiative-%02d", index), InitiativeID: "initiative", Body: body, BodyData: bodyData, User: user, CreatedAt: at,
				})
			}
		}
		view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"physical": data})
		read, found, err := view.BeginPulseRead(t.Context(), "physical", true)
		if err != nil || !found || len(read.Snapshot.Recent) != 12 {
			t.Fatal("body scaling failed ordinary feed/unread index", repeat, found, err)
		}
		current := view.metadataResidency.work.used
		if held != 0 && held != current {
			t.Fatal("10x update Body/BodyData changed retained index work", held, current)
		}
		held = current
		target := read.Snapshot.Recent[0]
		workLimit := view.metadataResidency.work.limit
		view.metadataResidency.work.limit = held + 1
		if _, err := read.MatchSearch(t.Context(), target, "needle"); !errors.Is(err, ErrMetadataWorkBudget) || view.metadataResidency.work.used != held {
			t.Fatal("streamed-search quota error leaked work", err)
		}
		view.metadataResidency.work.limit = workLimit
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := read.MatchSearch(cancelled, target, "needle"); !errors.Is(err, context.Canceled) || view.metadataResidency.work.used != held {
			t.Fatal("streamed-search cancellation leaked work", err)
		}
		// Without a stored directory index, the first search keeps a small one for its read.
		if _, err := read.MatchSearch(t.Context(), target, "needle"); err != nil {
			t.Fatal(err)
		}
		retained := view.metadataResidency.work.used
		if retained-held > 1<<10 {
			t.Fatal("author index holds more than its one person", held, retained)
		}
		expected := strings.ToLower(body + "\n" + user.DisplayName + "\n" + user.Name)
		for _, entry := range read.Snapshot.Recent {
			if entry.Search != "" || !reflect.DeepEqual(entry.Mentions, []string{user.ID}) {
				t.Fatal("full search text retained or transient mention extraction changed")
			}
			for _, query := range []string{"FinalΣ", "σ\nDisplayΣ", "DisplayΣ\nAuthor\xffName", "padding padding", "absent", "\xff"} {
				search := strings.ToLower(query)
				got, err := read.MatchSearch(t.Context(), entry, search)
				if err != nil || got != strings.Contains(expected, search) {
					t.Fatalf("streamed search differs repeat=%d query=%q got=%t err=%v", repeat, query, got, err)
				}
				if view.metadataResidency.work.used != retained {
					t.Fatal("search retained its parser/query allowance")
				}
			}
		}
		if err := read.LoadUpdates(t.Context(), target.Kind, target.SourceID, []string{target.UpdateID}); err != nil {
			t.Fatal("complete selected update failed after compact index", err)
		}
		update := read.Snapshot.InitiativeUpdates[target.SourceID][0]
		if update.Body != body || update.BodyData["text"] != body || view.metadataResidency.work.used <= held {
			t.Fatal("selected update was truncated or not charged through use")
		}
		read.Close()
		if view.metadataResidency.work.used != 0 {
			t.Fatal("selected body scaling leaked work")
		}
		summary, _, err := view.BeginPulseScheduleRead(t.Context(), "physical")
		if err != nil {
			t.Fatal(err)
		}
		if err := summary.LoadSchedule(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := summary.LoadFeed(t.Context()); err != nil {
			t.Fatal("body scaling failed summary index", err)
		}
		currentSummary := view.metadataResidency.work.used
		if summaryHeld != 0 && summaryHeld != currentSummary {
			t.Fatal("10x update Body/BodyData changed retained summary work", summaryHeld, currentSummary)
		}
		summaryHeld = currentSummary
		summary.Close()
		if view.metadataResidency.work.used != 0 || view.WorkspaceMetadataDecodes() != 0 {
			t.Fatal("summary body scaling leaked work or decoded full metadata")
		}
		view.releaseMetadataLogicalSources()
		t.Logf("update_body_bytes=%d updates=12 retained_feed_unread_work=%d retained_summary_work=%d", len(body), held, summaryHeld)
	}
}

func TestScaleHotPulseGroupWireTimestamps(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, project, initiative := f.data.Workspace.URLKey, idgen.New("pulse-wire-project-"), idgen.New("pulse-wire-initiative-")
	at := time.Date(2026, 11, 14, 9, 17, 33, 987654321, time.FixedZone(strings.Repeat("detached-pulse-zone", 1000), 5*3600+45*60+31))
	edited, due := at.Add(time.Minute), at.Add(time.Hour)
	var wantProject domain.Project
	var wantInitiative domain.Initiative
	var wantProjectUpdate domain.ProjectUpdate
	var wantInitiativeUpdate domain.InitiativeUpdate
	var cursors map[string]time.Time
	if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(t.Context(), "workspace fixture"), "projects", "initiatives", "projectUpdates", "initiativeUpdates", "settings"), workspace, "scale_p21.pulse_wire_seed", "", nil, func(data *domain.Bootstrap) error {
		wantProject = domain.Project{ID: project, Name: "Wire project", CreatedAt: at, UpdatedAt: edited}
		wantInitiative = domain.Initiative{
			ID: initiative, Name: "Wire initiative", Creator: data.Viewer, CreatedAt: at, UpdatedAt: edited,
			ContributingTeamIDs: []string{}, LabelIDs: []string{}, ProjectIDs: []string{}, ParentInitiativeIDs: []string{},
			Resources: []domain.InitiativeResource{},
			Comments:  []domain.Comment{}, DescriptionHistory: []domain.InitiativeDescriptionRevision{},
			UpdateSchedule:    domain.InitiativeUpdateSchedule{Cadence: "none", Weekday: 1, TimeRange: "09:00-12:00"},
			NotificationRules: domain.InitiativeNotificationRules{DescriptionChanges: true, NewUpdate: true},
		}
		data.Projects = append(data.Projects, wantProject)
		data.Initiatives = append(data.Initiatives, wantInitiative)
		bodyData := map[string]any{"stamp": at, "pointer": &edited, "nested": map[string]any{"when": due},
			"content": []any{map[string]any{"type": "userMention", "id": data.Viewer.ID}}}
		wantProjectUpdate = domain.ProjectUpdate{ID: project + "-update", ProjectID: project,
			Body: "Wire project body", BodyData: bodyData, User: data.Viewer, CreatedAt: at, EditedAt: &edited, DueAt: &due,
			Comments:    []domain.Comment{{ID: project + "-comment", Body: "Complete comment", CreatedAt: at, EditedAt: &edited, User: data.Viewer, BodyData: bodyData}},
			Attachments: []domain.Attachment{{ID: project + "-attachment", CreatedAt: at, Creator: data.Viewer}},
			Snapshot:    &domain.PulseSnapshot{CapturedAt: at, Status: "wire"},
		}
		wantInitiativeUpdate = domain.InitiativeUpdate{ID: initiative + "-update", InitiativeID: initiative,
			Body: "Wire initiative body", BodyData: bodyData, User: data.Viewer, CreatedAt: edited, EditedAt: &edited,
			Comments: []domain.Comment{}, Reactions: map[string][]string{},
			Snapshot: &domain.PulseSnapshot{CapturedAt: at, Status: "wire"},
		}
		data.ProjectUpdates[project] = []domain.ProjectUpdate{wantProjectUpdate}
		data.InitiativeUpdates[initiative] = []domain.InitiativeUpdate{wantInitiativeUpdate}
		cursors = map[string]time.Time{data.Viewer.ID: at}
		data.Settings["pulseDeliveryCursors"] = cursors
		return nil
	}); err != nil {
		t.Fatal("supported native timestamp producer failed", err)
	}
	native := scaleHotLogoStore(t, map[string]domain.Bootstrap{workspace: {
		Workspace:         f.data.Workspace,
		Projects:          []domain.Project{wantProject},
		Initiatives:       []domain.Initiative{wantInitiative},
		ProjectUpdates:    map[string][]domain.ProjectUpdate{project: {wantProjectUpdate}},
		InitiativeUpdates: map[string][]domain.InitiativeUpdate{initiative: {wantInitiativeUpdate}},
		Settings:          map[string]any{"pulseDeliveryCursors": cursors},
	}})
	for _, phase := range []string{"native", "warm", "reloaded"} {
		projectStamp, initiativeStamp := at, edited
		if phase == "reloaded" {
			reloadFromRows(t, f.SQLiteStore, workspace)
		}
		if phase != "native" {
			// JSON stores offsets to minute precision, dropping the 31 offset seconds.
			projectStamp, initiativeStamp = at.Add(31*time.Second), edited.Add(31*time.Second)
		}
		wantRecent := []*PulseFeedEntry{
			{Kind: "initiative", SourceID: initiative, UpdateID: wantInitiativeUpdate.ID, AuthorID: wantInitiativeUpdate.User.ID,
				CreatedAt: edited, Score: PulsePopularScore(0, 0, initiativeStamp), Mentions: []string{wantInitiativeUpdate.User.ID}},
			{Kind: "project", SourceID: project, UpdateID: wantProjectUpdate.ID, AuthorID: wantProjectUpdate.User.ID,
				CreatedAt: at, Score: PulsePopularScore(1, 0, projectStamp), Comments: 1, Mentions: []string{wantProjectUpdate.User.ID}},
		}
		wantStamps := []time.Time{initiativeStamp, projectStamp}
		view := native
		if phase != "native" {
			var err error
			view, err = f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
		}
		read, found, err := view.BeginPulseRead(t.Context(), workspace, true)
		if err != nil || !found {
			t.Fatal("detached fixed-zone read rejected", phase, found, err)
		}
		scaleHotPulseWireEqual(t, read.Snapshot.Recent, wantRecent)
		scaleHotPulseWireEqual(t, read.Snapshot.Popular, []*PulseFeedEntry{wantRecent[1], wantRecent[0]})
		for index, entry := range read.Snapshot.Recent {
			if !entry.CreatedAt.Equal(wantStamps[index]) || entry.CreatedAt.UnixNano() != wantStamps[index].UnixNano() {
				t.Fatal("wire projection changed ordering/score instant", phase)
			}
			match, err := read.MatchSearch(t.Context(), entry, strings.ToLower("wire"))
			if err != nil || !match {
				t.Fatal("BodyData timestamps changed search", phase, err)
			}
		}
		for _, target := range []struct{ kind, id string }{{"project", project}, {"initiative", initiative}} {
			if err := read.LoadUpdates(t.Context(), target.kind, target.id, nil); err != nil {
				t.Fatal("detached fixed-zone detail rejected", phase, err)
			}
			snapshot, err := read.LoadLatestSnapshot(t.Context(), target.kind, target.id)
			if err != nil {
				t.Fatal("detached fixed-zone composer snapshot rejected", phase, err)
			}
			if err := read.LoadSource(t.Context(), target.kind, target.id); err != nil {
				t.Fatal("detached fixed-zone source rejected", phase, err)
			}
			if target.kind == "project" {
				scaleHotPulseWireEqual(t, read.Snapshot.ProjectUpdates[project], []domain.ProjectUpdate{wantProjectUpdate})
				scaleHotPulseWireEqual(t, snapshot, wantProjectUpdate.Snapshot)
				index := slices.IndexFunc(read.Snapshot.Projects, func(source domain.Project) bool { return source.ID == project })
				if index < 0 {
					t.Fatal("project source missing")
				}
				scaleHotPulseWireEqual(t, read.Snapshot.Projects[index], wantProject)
			} else {
				scaleHotPulseWireEqual(t, read.Snapshot.InitiativeUpdates[initiative], []domain.InitiativeUpdate{wantInitiativeUpdate})
				scaleHotPulseWireEqual(t, snapshot, wantInitiativeUpdate.Snapshot)
				index := slices.IndexFunc(read.Snapshot.Initiatives, func(source domain.Initiative) bool { return source.ID == initiative })
				if index < 0 {
					t.Fatal("initiative source missing")
				}
				scaleHotPulseWireEqual(t, read.Snapshot.Initiatives[index], wantInitiative)
			}
		}
		if phase == "native" {
			stamp, ok := read.Snapshot.ProjectUpdates[project][0].BodyData["stamp"].(time.Time)
			if !ok || !stamp.Equal(at) || stamp.Location().String() == at.Location().String() {
				t.Fatal("detached time retained a native Location graph or changed instant")
			}
		} else if stamp := read.Snapshot.ProjectUpdates[project][0].BodyData["stamp"]; stamp != "2026-11-14T09:17:33.987654321+05:45" {
			t.Fatal("persisted BodyData timestamp changed", phase, stamp)
		}
		read.Close()
		schedule, found, err := view.BeginPulseScheduleRead(t.Context(), workspace)
		if err != nil || !found {
			t.Fatal(found, err)
		}
		if err := schedule.LoadSchedule(t.Context()); err != nil {
			t.Fatal("detached fixed-zone cursor rejected", phase, err)
		}
		scaleHotPulseWireEqual(t, schedule.Snapshot.Settings["pulseDeliveryCursors"], cursors)
		schedule.Close()
		if view.metadataResidency.work.used != 0 || view.WorkspaceMetadataDecodes() != 0 {
			t.Fatal("wire timestamp read leaked work or decoded full metadata", phase)
		}
		view.releaseMetadataLogicalSources()
	}
}

// An update listing keeps every visited update until Close. Each one holds
// its measured size, not the decode estimate of its fields, so concurrent
// listings of a long project history fit the read share (#327).
func TestScaleHotPulseUpdateListingHoldsMeasuredWork(t *testing.T) {
	const count = 200
	user := domain.User{ID: "person", Name: "Author", DisplayName: "Author", Email: "author@example.test", Active: true}
	data := domain.Bootstrap{
		Workspace:         domain.Workspace{ID: "workspace", URLKey: "logical"},
		Projects:          []domain.Project{{ID: "project", Name: "Source"}},
		Users:             []domain.User{user},
		ProjectUpdates:    map[string][]domain.ProjectUpdate{},
		InitiativeUpdates: map[string][]domain.InitiativeUpdate{},
	}
	for index := range count {
		data.ProjectUpdates["project"] = append(data.ProjectUpdates["project"], domain.ProjectUpdate{
			ID: fmt.Sprintf("update-%04d", index), ProjectID: "project", Body: "Release status update", Health: "onTrack",
			User: user, CreatedAt: time.Date(2026, 11, 14, 1, 0, index, 0, time.UTC),
			Snapshot: &domain.PulseSnapshot{Status: strings.Repeat("s", 4096)},
		})
	}
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"physical": data})
	for _, lend := range []bool{false, true} {
		read, found, err := view.BeginPulseSourceRead(t.Context(), "physical")
		if err != nil || !found {
			t.Fatal("source read failed", found, err)
		}
		base := view.MetadataWorkUsedForTesting()
		view.MetadataWorkPeakForTesting()
		var updates []domain.ProjectUpdate
		if err := read.VisitUpdateBodies(t.Context(), "project", "project", nil, lend, func(_ int, value any) error {
			updates = append(updates, value.(domain.ProjectUpdate))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		held, peak := view.MetadataWorkUsedForTesting()-base, view.MetadataWorkPeakForTesting()-base
		if len(updates) != count || updates[count-1].ID != fmt.Sprintf("update-%04d", count-1) || updates[0].User.Email != user.Email || updates[0].Snapshot != nil {
			t.Fatal("listing changed the visited updates")
		}
		// The estimate of one update is about 50 KB; what one keeps is
		// under 2 KB. The author index of one person is all a loan keeps.
		if lend && held > 1<<10 || !lend && (held <= 0 || held > count*4<<10) || peak > held+256<<10 {
			t.Fatalf("lend=%t held %d bytes (peak %d) for %d updates", lend, held, peak, count)
		}
		read.Close()
		if view.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("listing leaked work after Close")
		}
		t.Logf("lend=%t updates=%d held=%d peak=%d", lend, count, held, peak)
	}
}

func TestPulseLightEscapedMention(t *testing.T) {
	repo := genericJSONRepo(t)
	builder := genericJsonBuilder(t)
	builder.storage.genericStore = repo
	raw := `"Hello \u0040vi\u0065wer"`
	body, err := builder.writeGenericJSONPart(reflect.TypeFor[string](), legacySessionJSONPart{strings.NewReader(raw), 0, int64(len(raw))}, 4096)
	if err != nil {
		t.Fatal(err)
	}
	var scratch [4096]byte
	handles := map[string]string{"viewer": "person"}
	if possible, err := pulseMentionBytes(t.Context(), body, "@", scratch[:], handles); err != nil || !possible {
		t.Fatal("escaped handle", possible, err)
	}
	text, err := body.WireValue(t.Context(), int(body.cost))
	if err != nil || !slices.Equal(PulseMentions(text.String(), nil, handles), []string{"person"}) {
		t.Fatal("mention", text, err)
	}
	if possible, err := pulseMentionBytes(t.Context(), body, "@", scratch[:], nil); err != nil || possible {
		t.Fatal("no viewer handles", possible, err)
	}
	for _, tc := range []struct {
		body string
		want bool
	}{
		{"@viewer", true}, {"@someoneElse", false}, {"@VIEWER. more", true}, {"@viewer.more", false}, {"@viewerÉ", false}, {"@Viewer@other", false},
	} {
		n, err := builder.writeValue(reflect.ValueOf(tc.body), 0, false)
		if err != nil {
			t.Fatal(err)
		}
		if possible, err := pulseMentionBytes(t.Context(), n, "@", scratch[:], handles); err != nil || possible != tc.want {
			t.Fatal(tc.body, possible, err)
		}
		if tc.body == "@viewer" {
			for edge := 1; edge < len(tc.body); edge++ {
				if possible, err := pulseMentionBytes(t.Context(), n, "@", scratch[:edge], handles); err != nil || !possible {
					t.Fatal("split handle", edge, possible, err)
				}
			}
		}
	}
	// The viewer ID spans two reads.
	raw = `{"padding":"` + strings.Repeat("z", len(scratch)-16-len(`{"padding":"","type":"userMention","id":"`)-3) + `","type":"userMention","id":"viewer"}`
	data, err := builder.writeGenericJSONPart(reflect.TypeFor[map[string]any](), legacySessionJSONPart{strings.NewReader(raw), 0, int64(len(raw))}, 16384)
	if err != nil {
		t.Fatal(err)
	}
	if possible, err := pulseMentionBytes(t.Context(), data, "viewer", scratch[:], nil); err != nil || !possible {
		t.Fatal("split ID", possible, err)
	}
}

func TestPulseLightMentionReadBytes(t *testing.T) {
	const size = 3 << 20
	builder := genericJsonBuilder(t)
	body, err := builder.writeValue(reflect.ValueOf(strings.Repeat("x", size)), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	var scratch [4096]byte
	defer metadataLogicalSpoolCounting.Store(metadataLogicalSpoolCounting.Load())
	counts := CountMetadataReadsForTesting()
	before := counts()
	possible, err := pulseMentionBytes(t.Context(), body, "@", scratch[:], map[string]string{"renamed": "viewer"})
	read := counts().SpoolBytes - before.SpoolBytes
	if err != nil || possible || read != size {
		t.Fatalf("possible=%v error=%v read=%d want=%d", possible, err, read, size)
	}
}

func TestPulseUpdateDirectoryAuthors(t *testing.T) {
	old := domain.User{ID: "writer", Name: "oldhandle", DisplayName: "Old Author", AvatarURL: "old.png"}
	current := domain.User{ID: old.ID, Name: "newhandle", DisplayName: "New Author", Email: "directory@example.test"}
	missing := domain.User{ID: "former", DisplayName: "Former author"}
	data := domain.Bootstrap{
		Workspace:      domain.Workspace{ID: "workspace", URLKey: "profile"},
		Users:          []domain.User{current},
		ProjectUpdates: map[string][]domain.ProjectUpdate{"p": {{ID: "update", User: old, Body: "Progress", Comments: []domain.Comment{{User: missing}, {User: old}}}}},
	}
	ctx := t.Context()
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"profile": data})
	read, ok, err := view.BeginPulseRead(ctx, "profile", true)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer read.Close()
	if _, ok, err := metadataAggregateUserIndexOf(ctx, read.field("users")); err != nil || !ok {
		t.Fatal("directory index", ok, err)
	}
	entry := read.Snapshot.Recent[0]
	read.onAuthor = func() { t.Fatal("body match projected a directory user") }
	if match, err := read.MatchSearch(ctx, entry, "progress"); err != nil || !match {
		t.Fatal("body match", match, err)
	}
	read.onAuthor = nil
	for q, want := range map[string]bool{"oldhandle": false, "old author": false, "newhandle": true, "new author": true, "progress": true} {
		if got, err := read.MatchSearch(ctx, entry, q); err != nil || got != want {
			t.Errorf("search %q = %t, want %t, error %v", q, got, want, err)
		}
	}
	check := func(u domain.ProjectUpdate) {
		t.Helper()
		want := old
		want.DisplayName, want.Name, want.AvatarURL = current.DisplayName, current.Name, current.AvatarURL
		if !reflect.DeepEqual(u.User, want) || !reflect.DeepEqual(u.Comments[1].User, want) || !reflect.DeepEqual(u.Comments[0].User, missing) {
			t.Error("expected current display fields and preserved attribution")
		}
	}
	if _, err := read.LoadUpdatePage(ctx, "project", "p", 0, 1); err != nil {
		t.Fatal(err)
	}
	check(read.Snapshot.ProjectUpdates["p"][0])
	if err := read.VisitUpdates(ctx, "project", "p", func(v any) error { check(v.(domain.ProjectUpdate)); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := read.VisitUpdateBodies(ctx, "project", "p", nil, true, func(_ int, v any) error { check(v.(domain.ProjectUpdate)); return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestPulseAuthorIndexFallback(t *testing.T) {
	stored := domain.User{ID: "writer", DisplayName: "Stored"}
	data := domain.Bootstrap{
		Workspace:      domain.Workspace{ID: "workspace", URLKey: "profile"},
		Users:          []domain.User{{ID: stored.ID, DisplayName: "Current"}},
		ProjectUpdates: map[string][]domain.ProjectUpdate{"p": {{ID: "update", User: stored, Comments: []domain.Comment{{User: stored}}}}},
	}
	ctx := t.Context()
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"profile": data})
	for _, incomplete := range []bool{false, true} {
		read, ok, err := view.BeginPulseSourceRead(ctx, "profile")
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		defer read.Close()
		entries, err := read.LoadFeedPage(ctx, "all", nil, time.Time{}, "")
		if err != nil || len(entries) != 1 {
			t.Fatal("feed", len(entries), err)
		}
		frame := read.field("users")
		if incomplete {
			index, ok, err := metadataAggregateUserIndexOf(ctx, frame)
			if err != nil || !ok || len(index.users[stored.ID]) != 1 {
				t.Fatal("directory index", ok, err)
			}
			index.complete = false
			frame.source.storeUserIndex(frame, index)
		}
		for term, want := range map[string]bool{"stored": false, "current": true} {
			if matched, err := read.MatchSearch(ctx, entries[0], term); err != nil || matched != want {
				t.Fatalf("incomplete=%v term=%s matched=%v error=%v", incomplete, term, matched, err)
			}
		}
		if err := read.LoadUpdates(ctx, "project", "p", nil); err != nil {
			t.Fatal(err)
		}
		updates := read.Snapshot.ProjectUpdates["p"]
		if len(updates) != 1 || updates[0].User.DisplayName != "Current" || updates[0].Comments[0].User.DisplayName != "Current" {
			t.Fatal("expected current attribution")
		}
		if idx, present := frame.source.userIndex(frame); present != incomplete || idx.complete {
			t.Fatal("read populated a directory index")
		}
		read.Close()
		if used := view.MetadataWorkUsedForTesting(); used != 0 {
			t.Fatalf("retained %d bytes after closing", used)
		}
	}
}

func pulseTestProfileBytes(u domain.User) int {
	profile := &pulseAuthor{Name: u.Name, DisplayName: u.DisplayName, AvatarURL: u.AvatarURL}
	return int(decodedValueBytes(reflect.ValueOf(profile))) + len(u.ID) + 128
}

func TestPulseAuthorCacheReservation(t *testing.T) {
	ctx := t.Context()
	user := domain.User{ID: "a", Name: "author", DisplayName: "Author", AvatarURL: strings.Repeat("x", 2048)}
	other := user
	other.ID = "b"
	data := domain.Bootstrap{Workspace: domain.Workspace{ID: "workspace", URLKey: "profile"}, Users: []domain.User{user, other}}
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"profile": data})
	read, ok, err := view.BeginPulseSourceRead(ctx, "profile")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer read.Close()
	if _, ok, err := metadataAggregateUserIndexOf(ctx, read.field("users")); err != nil || !ok {
		t.Fatal("directory index", ok, err)
	}
	base := view.MetadataWorkUsedForTesting()
	view.MetadataWorkPeakForTesting()
	for range 2 {
		if a, err := read.author(ctx, user.ID); err != nil || a == nil || a.AvatarURL != user.AvatarURL {
			t.Fatal("profile", err)
		}
		if got := view.MetadataWorkUsedForTesting() - base; got != pulseTestProfileBytes(user) {
			t.Fatalf("retained %d bytes for one profile, want %d", got, pulseTestProfileBytes(user))
		}
	}
	// Leave room to decode an identical profile, one byte short of keeping it.
	held := view.MetadataWorkUsedForTesting()
	restore := view.SetMetadataWorkLimitForTesting(view.MetadataWorkPeakForTesting() + held - base - 1)
	defer restore()
	if a, err := read.author(ctx, other.ID); err != nil || a == nil || a.AvatarURL != other.AvatarURL {
		t.Fatal("uncached profile", err)
	}
	if len(read.authors) != 1 || read.authors[user.ID] == nil || view.MetadataWorkUsedForTesting() != held {
		t.Fatal("declined profile changed retained work")
	}
	read.Close()
	read.Close()
	if view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("read retained profile work")
	}
}

func TestPulseAuthorProjectionCount(t *testing.T) {
	ctx := t.Context()
	data := domain.Bootstrap{Workspace: domain.Workspace{ID: "workspace", URLKey: "profile"}, ProjectUpdates: map[string][]domain.ProjectUpdate{}}
	for i := range 20 {
		id := fmt.Sprint(i)
		data.Users = append(data.Users, domain.User{ID: id, Name: "writer" + id, DisplayName: "Current " + id, AvatarURL: "picture" + id})
	}
	user := func(i int) domain.User { return domain.User{ID: data.Users[i%20].ID, DisplayName: "Stored"} }
	for i := range 50000 {
		u := domain.ProjectUpdate{ID: fmt.Sprint(i), ProjectID: "other", Body: "Report", User: user(i)}
		if i == 49999 {
			u.User = domain.DeletedUserIdentity(u.User.ID)
		}
		if i < 1000 {
			u.ProjectID = "p"
			for j := range 5 {
				u.Comments = append(u.Comments, domain.Comment{User: user(i + j + 1)})
			}
		}
		data.ProjectUpdates[u.ProjectID] = append(data.ProjectUpdates[u.ProjectID], u)
	}
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"profile": data})
	read, ok, err := view.BeginPulseSourceRead(ctx, "profile")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer read.Close()
	if _, ok, err := metadataAggregateUserIndexOf(ctx, read.field("users")); err != nil || !ok {
		t.Fatal("directory index", ok, err)
	}
	projections := 0
	read.onAuthor = func() { projections++ }
	held, pages := view.MetadataWorkUsedForTesting(), len(read.releases)
	visited := 0
	err = read.VisitUpdateBodies(ctx, "project", "p", nil, true, func(i int, v any) error {
		u := v.(domain.ProjectUpdate)
		if u.User.DisplayName != data.Users[i%20].DisplayName || len(u.Comments) != 5 {
			t.Fatalf("update %d", i)
		}
		for j, c := range u.Comments {
			if c.User.AvatarURL != data.Users[(i+j+1)%20].AvatarURL {
				t.Fatalf("reply %d/%d", i, j)
			}
		}
		visited++
		return nil
	})
	for _, u := range data.Users {
		held += pulseTestProfileBytes(u)
	}
	if err != nil || visited != 1000 || projections != 20 || len(read.releases) != pages || view.MetadataWorkUsedForTesting() != held {
		t.Fatalf("visited %d, projected %d, extra reservations %d, error %v", visited, projections, len(read.releases)-pages, err)
	}
	entries, err := read.LoadFeedPage(ctx, "all", nil, time.Time{}, "")
	if err != nil || len(entries) != 50000 {
		t.Fatal("feed", len(entries), err)
	}
	held, pages = view.MetadataWorkUsedForTesting(), len(read.releases)
	for _, entry := range entries {
		want := entry.UpdateID != "49999"
		if match, err := read.MatchSearch(ctx, entry, "current "+entry.AuthorID+"\nwriter"+entry.AuthorID); err != nil || match != want {
			t.Fatalf("search update %s matched=%t, error %v", entry.UpdateID, match, err)
		}
	}
	if projections != 20 || len(read.releases) != pages || view.MetadataWorkUsedForTesting() != held {
		t.Fatalf("search projected %d more authors, extra reservations %d", projections-20, len(read.releases)-pages)
	}
	if err := read.LoadUpdates(ctx, "project", "p", []string{"0"}); err != nil || len(read.releases) != pages+1 {
		t.Fatalf("one selected update retained %d reservations, error %v", len(read.releases)-pages, err)
	}
	read.Close()
	if view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("read retained work")
	}
}

func TestPulseAuthorCacheLimit(t *testing.T) {
	ctx := t.Context()
	data := domain.Bootstrap{Workspace: domain.Workspace{ID: "workspace", URLKey: "profile"}}
	for i := range 257 {
		data.Users = append(data.Users, domain.User{ID: fmt.Sprint(i), DisplayName: "Current"})
	}
	data.ProjectUpdates = map[string][]domain.ProjectUpdate{"p": {{ID: "last", User: domain.User{ID: "256"}}}}
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"profile": data})
	read, ok, err := view.BeginPulseSourceRead(ctx, "profile")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer read.Close()
	if _, ok, err := metadataAggregateUserIndexOf(ctx, read.field("users")); err != nil || !ok {
		t.Fatal("directory index", ok, err)
	}
	base, pages := view.MetadataWorkUsedForTesting(), len(read.releases)
	projections := 0
	read.onAuthor = func() { projections++ }
	for _, user := range data.Users[:256] {
		if a, err := read.author(ctx, user.ID); err != nil || a == nil || a.DisplayName != "Current" {
			t.Fatal("projection", user.ID, err)
		}
	}
	if len(read.authors) != 256 || read.authors["256"] != nil || len(read.releases) != pages {
		t.Fatal("unexpected cache or retained projections", len(read.authors), len(read.releases)-pages)
	}
	for range 1000 {
		if a, err := read.author(ctx, "256"); err != nil || a == nil || a.DisplayName != "Current" {
			t.Fatal("replacement profile", err)
		}
	}
	if projections != 257 || len(read.authors) != 1 || read.authors["256"] == nil ||
		view.MetadataWorkUsedForTesting() != base+pulseTestProfileBytes(data.Users[256]) || len(read.releases) != pages {
		t.Fatalf("after replacement: %d projections, %d cached", projections, len(read.authors))
	}
	if err := read.LoadUpdates(ctx, "project", "p", nil); err != nil {
		t.Fatal(err)
	}
	if read.Snapshot.ProjectUpdates["p"][0].User.DisplayName != "Current" || projections != 257 || len(read.releases) != pages+1 {
		t.Fatal("expected the selected update to reuse the replacement profile")
	}
	read.Close()
	if view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("replacement profile retained after close")
	}
}

func TestPulseAuthorOutputLifetime(t *testing.T) {
	ctx := t.Context()
	data := domain.Bootstrap{Workspace: domain.Workspace{ID: "workspace", URLKey: "profile"}}
	for i := range 257 {
		data.Users = append(data.Users, domain.User{ID: fmt.Sprint(i), DisplayName: "Current"})
	}
	data.Users[0].AvatarURL = strings.Repeat("x", 256<<10)
	data.ProjectUpdates = map[string][]domain.ProjectUpdate{"p": {{
		ID: "selected", User: domain.User{ID: "0"}, Comments: []domain.Comment{{User: domain.User{ID: "0"}}},
	}}}
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"profile": data})
	read, ok, err := view.BeginPulseSourceRead(ctx, "profile")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer read.Close()
	if _, ok, err := metadataAggregateUserIndexOf(ctx, read.field("users")); err != nil || !ok {
		t.Fatal("directory index", ok, err)
	}
	if err := read.LoadUpdates(ctx, "project", "p", nil); err != nil {
		t.Fatal(err)
	}
	held := view.MetadataWorkUsedForTesting()
	for _, u := range data.Users[1:] {
		if a, err := read.author(ctx, u.ID); err != nil || a == nil {
			t.Fatal(u.ID, err)
		}
	}
	update := read.Snapshot.ProjectUpdates["p"][0]
	if read.authors["0"] != nil || update.User.AvatarURL != data.Users[0].AvatarURL || update.Comments[0].User.AvatarURL != data.Users[0].AvatarURL {
		t.Fatal("expected the update and reply to retain the evicted profile")
	}
	if got, want := view.MetadataWorkUsedForTesting(), held+pulseTestProfileBytes(data.Users[256]); got != want {
		t.Fatalf("selected output holds %d bytes after cache replacement, want %d", got, want)
	}
	read.Close()
	if view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("selected profile retained after close")
	}
}
