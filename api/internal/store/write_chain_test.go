package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// logical returns the JSON of the named fields of the view's
// installed logical generation of workspace, with its stamp.
func writeChainLogical(t *testing.T, view *SQLiteStore, workspace string, fields ...string) (map[string]string, copyStamp) {
	t.Helper()
	source, err := view.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(t.Context()), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	return writeChainFields(t, decodeLogicalSource(t, source), fields...), source.Stamp()
}

func writeChainFields(t *testing.T, data domain.Bootstrap, fields ...string) map[string]string {
	t.Helper()
	result := map[string]string{}
	value := reflect.ValueOf(data)
	for _, name := range fields {
		index, _, ok := metadataLogicalField(name)
		if !ok {
			t.Fatalf("unknown field %s", name)
		}
		raw, err := json.Marshal(value.Field(index).Interface())
		if err != nil {
			t.Fatal(err)
		}
		result[name] = string(raw)
	}
	return result
}

func writeChainPolicy(t *testing.T, view *SQLiteStore, workspace string) string {
	t.Helper()
	view.mu.RLock()
	data := view.workspaces[workspace]
	view.mu.RUnlock()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func writeChainRow(t *testing.T, f scaleFixture, workspace, field, key string) []byte {
	t.Helper()
	var raw []byte
	err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`, workspace, field, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// API key telemetry writes the same rows in a serving store and a view that
// mirrors legacy warm state. The serving image keeps the stored timestamps
// for rows skipped by the usage predicate.
func TestAPIKeyUseDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	at := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	recent, past := at.Add(-30*time.Second), at.Add(-time.Hour)
	key := func(id, name string) domain.APIKey {
		return domain.APIKey{ID: id, Name: name, CreatorID: f.data.Viewer.ID, Scopes: []string{"read"}, TeamIDs: []string{}, TeamRestriction: "all", CreatedAt: at.Add(-48 * time.Hour)}
	}
	grant := func(id string) domain.OAuthAuthorization {
		return domain.OAuthAuthorization{ID: id, ClientID: "sw293-client", UserID: f.data.Viewer.ID, Scopes: []string{"read"}, CreatedAt: at.Add(-48 * time.Hour)}
	}
	revokedKey, revokedGrant := key("sw293-key", "revoked"), grant("sw293-grant")
	revokedKey.RevokedAt, revokedGrant.RevokedAt = &past, &past
	throttledKey, throttledGrant := key("sw293-key", "throttled"), grant("sw293-grant")
	throttledKey.LastUsedAt, throttledGrant.LastUsedAt = &recent, &recent
	cases := []struct {
		name    string
		keys    []domain.APIKey
		grants  []domain.OAuthAuthorization
		use     apiKeyUse
		changed bool
	}{
		{"active", []domain.APIKey{key("sw293-other", "other"), key("sw293-key", "active")}, []domain.OAuthAuthorization{grant("sw293-grant")},
			apiKeyUse{workspace: workspace, keyID: "sw293-key", authorizationID: "sw293-grant", at: at}, true},
		{"revoked", []domain.APIKey{revokedKey}, []domain.OAuthAuthorization{revokedGrant},
			apiKeyUse{workspace: workspace, keyID: "sw293-key", authorizationID: "sw293-grant", at: at}, false},
		{"key-only", []domain.APIKey{key("sw293-key", "key only")}, []domain.OAuthAuthorization{grant("sw293-grant")},
			apiKeyUse{workspace: workspace, keyID: "sw293-key", at: at}, true},
		{"absent", []domain.APIKey{key("sw293-other", "absent")}, []domain.OAuthAuthorization{},
			apiKeyUse{workspace: workspace, keyID: "sw293-key", authorizationID: "sw293-grant", at: at}, false},
		{"duplicate-inline", []domain.APIKey{key("sw293-key", "first"), key("sw293-key", "second")}, []domain.OAuthAuthorization{grant("sw293-grant")},
			apiKeyUse{workspace: workspace, keyID: "sw293-key", authorizationID: "sw293-grant", at: at}, true},
		{"grant-throttled", []domain.APIKey{key("sw293-key", "active")}, []domain.OAuthAuthorization{throttledGrant},
			apiKeyUse{workspace: workspace, keyID: "sw293-key", authorizationID: "sw293-grant", at: at}, true},
		{"row-throttled", []domain.APIKey{throttledKey}, []domain.OAuthAuthorization{throttledGrant},
			apiKeyUse{workspace: workspace, keyID: "sw293-key", authorizationID: "sw293-grant", at: at}, true},
	}
	fields := []string{"apiKeys", "oauthAuthorizations"}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			seed := func() map[string]string {
				t.Helper()
				if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
				if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.sw293_seed", "", nil, func(data *domain.Bootstrap) error {
					data.APIKeys, data.OAuthAuthorizations = slices.Clone(test.keys), slices.Clone(test.grants)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				data, _ := f.WorkspaceMetadata(workspace)
				return writeChainFields(t, data, fields...)
			}
			rows := func() [][]byte {
				return [][]byte{writeChainRow(t, f, workspace, "apiKeys", "sw293-key"), writeChainRow(t, f, workspace, "oauthAuthorizations", "sw293-grant")}
			}
			reloaded := func() map[string]string {
				t.Helper()
				if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
				data, _ := f.WorkspaceMetadata(workspace)
				return writeChainFields(t, data, fields...)
			}

			// Bounded: the logical generation takes the use, the policy copy
			// and the generation of an unchanged workspace stay.
			seeded := seed()
			view, err := f.BoundedMetadataViewForTesting(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer view.releaseMetadataLogicalSources()
			policy := writeChainPolicy(t, view, workspace)
			before, beforeStamp := writeChainLogical(t, view, workspace, fields...)
			if !reflect.DeepEqual(before, seeded) {
				t.Fatalf("bounded view does not start from the seed: %v want %v", before, seeded)
			}
			if err := view.writeAPIKeyUse(t.Context(), test.use); err != nil {
				t.Fatal(err)
			}
			boundedWarm, stamp := writeChainLogical(t, view, workspace, fields...)
			boundedRows := rows()
			if writeChainPolicy(t, view, workspace) != policy || view.WorkspaceMetadataDecodes() != 0 || view.metadataResidency.work.used != 0 {
				t.Fatal("bounded telemetry changed the policy copy, decoded the workspace or leaked work admission")
			}
			if test.changed != !reflect.DeepEqual(boundedWarm, before) {
				t.Fatalf("bounded change = %t, want %t: %v", !reflect.DeepEqual(boundedWarm, before), test.changed, boundedWarm)
			}
			if test.changed && stamp != (copyStamp{workspaceID: beforeStamp.workspaceID, revision: -1}) || !test.changed && stamp != beforeStamp {
				t.Fatalf("bounded stamp %+v from %+v (changed %t)", stamp, beforeStamp, test.changed)
			}
			if err := view.writeAPIKeyUse(t.Context(), apiKeyUse{workspace: "sw293-missing", keyID: "sw293-key", at: at}); err != nil {
				t.Fatal("a workspace the server has not installed is skipped", err)
			}
			boundedSQL := reloaded()
			fresh, err := f.BoundedMetadataViewForTesting(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer fresh.releaseMetadataLogicalSources()
			freshLogical, _ := writeChainLogical(t, fresh, workspace, fields...)
			if !reflect.DeepEqual(freshLogical, boundedSQL) {
				t.Fatalf("bounded SQL-reloaded generation differs from the stored state:\n%v\n%v", freshLogical, boundedSQL)
			}

			// The serving store publishes the records committed by SQL.
			if again := seed(); !reflect.DeepEqual(again, seeded) {
				t.Fatalf("reseed differs: %v want %v", again, seeded)
			}
			if err := f.writeAPIKeyUse(t.Context(), test.use); err != nil {
				t.Fatal(err)
			}
			servingWarm, servingStamp := writeChainLogical(t, f.SQLiteStore, workspace, fields...)
			if test.name == "grant-throttled" || test.name == "row-throttled" {
				stored, err := readMetadataStamp(t.Context(), f.db, workspace)
				if err != nil || servingStamp != stored {
					t.Fatalf("serving stamp %+v, stored stamp %+v, error %v", servingStamp, stored, err)
				}
			}
			servingRows, servingSQL := rows(), reloaded()

			if !reflect.DeepEqual(servingWarm, servingSQL) {
				t.Fatalf("serving image differs from a reload\nwarm=%v\nreloaded=%v", servingWarm, servingSQL)
			}
			for index := range servingRows {
				if !bytes.Equal(servingRows[index], boundedRows[index]) {
					t.Fatalf("canonical row %d differs\nserving=%s\nview=%s", index, servingRows[index], boundedRows[index])
				}
			}
			if !reflect.DeepEqual(servingSQL, boundedSQL) {
				t.Fatalf("stored state differs\nserving=%v\nview=%v", servingSQL, boundedSQL)
			}
			inlineOrSkipped := test.name == "duplicate-inline" || test.name == "grant-throttled" || test.name == "row-throttled"
			if differs := !reflect.DeepEqual(boundedWarm, servingWarm); differs != inlineOrSkipped {
				t.Fatalf("view/serving divergence = %t, want %t\n%v\n%v", differs, inlineOrSkipped, boundedWarm, servingWarm)
			}
		})
	}
}

// peerEdit rewrites one stored record as another server would.
func peerEdit(t *testing.T, f scaleFixture, workspace, field, key string, edit func(map[string]any)) {
	t.Helper()
	raw := writeChainRow(t, f, workspace, field, key)
	if raw == nil {
		t.Fatalf("no stored %s %s", field, key)
	}
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	if edit == nil {
		if _, err := f.db.ExecContext(t.Context(), `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`, workspace, field, key); err != nil {
			t.Fatal(err)
		}
		return
	}
	edit(record)
	next, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`, next, workspace, field, key); err != nil {
		t.Fatal(err)
	}
}

func peerEditRaw(t *testing.T, f scaleFixture, workspace, field, key string, edit func([]byte) []byte) {
	t.Helper()
	raw := writeChainRow(t, f, workspace, field, key)
	if raw == nil {
		t.Fatalf("no stored %s %s", field, key)
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`, edit(raw), workspace, field, key); err != nil {
		t.Fatal(err)
	}
}

// TestConflictRefreshDifferential compares the conflict refresh
// (refreshConflictedMetadata) and the record refresh (RefreshMetadataRecord)
// of the legacy store with a bounded store after another server changed,
// deleted or renamed records: projects, a policy team, an agent session, a
// field the legacy refresh skips (projectUpdates) and an unknown field. The
// bounded store refreshes its logical generation (unknown stamp) and its
// policy copy only through the policy projection; it never copies records
// into the policy copy and never decodes the workspace.
func TestConflictRefreshDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	at := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	team := f.data.Teams[0]
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.sw293_refresh_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects,
			domain.Project{ID: "sw293-project-1", Name: "First", TeamIDs: []string{team.ID}, CreatedAt: at},
			domain.Project{ID: "sw293-project-2", Name: "Second", TeamIDs: []string{team.ID}, CreatedAt: at},
			domain.Project{ID: "sw293-project-3", Name: "Third", TeamIDs: []string{team.ID}, CreatedAt: at})
		if data.ProjectUpdates == nil {
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
		}
		data.ProjectUpdates["sw293-project-1"] = []domain.ProjectUpdate{{ID: "sw293-update", ProjectID: "sw293-project-1", Body: "Original", Health: "onTrack"}}
		data.AgentSessions = append(data.AgentSessions, domain.AgentSession{ID: "sw293-session", UserID: f.data.Viewer.ID, Title: "Original", IssueIDs: []string{}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fields := []string{"projects", "teams", "projectUpdates", "agentSessions"}
	view, err := f.BoundedMetadataViewForTesting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	legacyBefore, _ := f.WorkspaceMetadata(workspace)
	if before, _ := writeChainLogical(t, view, workspace, fields...); !reflect.DeepEqual(before, writeChainFields(t, legacyBefore, fields...)) {
		t.Fatal("bounded view does not start from the legacy copy")
	}
	// The stored state is what a legacy reload reads (after the legacy
	// copy's own comparison: the reload replaces that copy).
	stored := func() map[string]string {
		t.Helper()
		if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		data, _ := f.WorkspaceMetadata(workspace)
		return writeChainFields(t, data, fields...)
	}

	peerEdit(t, f, workspace, "projects", "sw293-project-1", func(record map[string]any) { record["name"] = "Peer renamed" })
	peerEdit(t, f, workspace, "projects", "sw293-project-2", nil)
	peerEdit(t, f, workspace, "teams", team.ID, func(record map[string]any) { record["name"] = "Peer team" })
	peerEdit(t, f, workspace, "agentSessions", "sw293-session", func(record map[string]any) { record["title"] = "Peer title" })
	updateKey := metadataRecordKeyFor("projectUpdates", "sw293-project-1", "sw293-update")
	peerEditRaw(t, f, workspace, "projectUpdates", updateKey, func(raw []byte) []byte { return bytes.Replace(raw, []byte("Original"), []byte("Peer body"), 1) })
	conflict := &metadataConflictError{keys: []metadataRecordKey{
		{"projects", "sw293-project-1"}, {"projects", "sw293-project-2"}, {"teams", team.ID},
		{"projectUpdates", updateKey}, {"sw293Unknown", "x"}, {"agentSessions", "sw293-session"}, {"projects", "sw293-missing"},
	}}
	for _, repo := range []*SQLiteStore{f.SQLiteStore, view} {
		refresh := repo.refreshConflictedMetadata(t.Context(), workspace)
		if err := refresh(errors.New("not a conflict")); err != nil {
			t.Fatal(err)
		}
		if err := refresh(fmt.Errorf("wrapped: %w", conflict)); err != nil {
			t.Fatal(err)
		}
		if err := repo.refreshConflictedMetadata(t.Context(), "sw293-missing")(conflict); err != nil {
			t.Fatal("a workspace the server has not installed is skipped", err)
		}
	}
	legacy, _ := f.WorkspaceMetadata(workspace)
	legacyFields := writeChainFields(t, legacy, fields...)
	boundedFields, stamp := writeChainLogical(t, view, workspace, fields...)
	if !reflect.DeepEqual(legacyFields, boundedFields) {
		t.Fatalf("refreshed records differ\nlegacy=%v\nbounded=%v", legacyFields, boundedFields)
	}
	if stamp.revision != -1 || view.WorkspaceMetadataDecodes() != 0 || view.metadataResidency.work.used != 0 {
		t.Fatalf("bounded refresh stamp %+v decodes %d work %d", stamp, view.WorkspaceMetadataDecodes(), view.metadataResidency.work.used)
	}
	view.mu.RLock()
	policy := view.workspaces[workspace]
	view.mu.RUnlock()
	if len(policy.Projects) != 0 || len(policy.AgentSessions) != 0 || len(policy.ProjectUpdates) != 0 {
		t.Fatal("bounded refresh copied records into the policy copy")
	}
	if policyTeams, _ := json.Marshal(policy.Teams); string(policyTeams) != legacyFields["teams"] {
		t.Fatalf("bounded policy teams %s want %s", policyTeams, legacyFields["teams"])
	}
	want := stored()
	for _, name := range []string{"projects", "teams", "agentSessions"} {
		if boundedFields[name] != want[name] {
			t.Fatalf("refreshed %s differs from the stored state\nrefreshed=%s\nstored=%s", name, boundedFields[name], want[name])
		}
	}
	if boundedFields["projectUpdates"] == want["projectUpdates"] {
		t.Fatal("the skipped projectUpdates field was refreshed")
	}

	// A single-record refresh (another server undid an agent reply).
	peerEdit(t, f, workspace, "agentSessions", "sw293-session", func(record map[string]any) { record["title"] = "Peer again" })
	for _, repo := range []*SQLiteStore{f.SQLiteStore, view} {
		if err := repo.RefreshMetadataRecord(t.Context(), workspace, "agentSessions", "sw293-session"); err != nil {
			t.Fatal(err)
		}
	}
	legacy, _ = f.WorkspaceMetadata(workspace)
	boundedFields, _ = writeChainLogical(t, view, workspace, fields...)
	if got, want := boundedFields["agentSessions"], writeChainFields(t, legacy, "agentSessions")["agentSessions"]; got != want || got != stored()["agentSessions"] {
		t.Fatalf("record refresh differs\nbounded=%s\nlegacy=%s", got, want)
	}
}

// TestIssueUpdateConflictRetry runs a HOT issue update whose
// first attempt conflicts on a project another server renamed, on the legacy
// store and on a bounded store: both rerun once on the stored project and
// return the same issue; the bounded store's retry base is its refreshed
// logical generation, never a policy copy with records patched in.
func TestIssueUpdateConflictRetry(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	at := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	var issues []domain.Issue
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.sw293_retry_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: "sw293-retry-project", Name: "Before", TeamIDs: []string{f.data.Teams[0].ID}, CreatedAt: at})
		for index := range 2 {
			issue := domain.Issue{ID: fmt.Sprint("sw293-retry-issue-", index), Identifier: fmt.Sprintf("%s-%d", f.data.Teams[0].Key, index+1), Number: index + 1, Version: 1,
				Creator: f.data.Viewer, Team: f.data.Teams[0], State: f.data.States[0], CreatedAt: at, UpdatedAt: at}
			issues = append(issues, issue)
			data.Issues = append(data.Issues, issue)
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
	policy := writeChainPolicy(t, view, workspace)
	input := domain.IssueUpdateInput{Title: new("Retried")}
	var outputs []domain.Issue
	for index, repo := range []*SQLiteStore{f.SQLiteStore, view} {
		name := fmt.Sprint("Peer renamed ", index)
		peerEdit(t, f, workspace, "projects", "sw293-retry-project", func(record map[string]any) { record["name"] = name })
		attempts := 0
		output, err := repo.UpdateIssueRecord(t.Context(), workspace, issues[index].ID, &issues[index].Version, IssueMutationScope{Payload: input}, func(data *domain.Bootstrap, current *domain.Issue) error {
			attempts++
			if attempts == 1 {
				current.Title = "First attempt"
				return &metadataConflictError{keys: []metadataRecordKey{{"projects", "sw293-retry-project"}}}
			}
			current.Title = *input.Title
			return nil
		})
		if err != nil || attempts != 2 {
			t.Fatalf("store %d: attempts=%d err=%v", index, attempts, err)
		}
		var projects string
		if index == 0 {
			legacy, _ := f.WorkspaceMetadata(workspace)
			projects = writeChainFields(t, legacy, "projects")["projects"]
		} else {
			logical, _ := writeChainLogical(t, view, workspace, "projects")
			projects = logical["projects"]
		}
		if !bytes.Contains([]byte(projects), []byte(`"name":"`+name+`"`)) {
			t.Fatalf("store %d retried without the stored project: %s", index, projects)
		}
		output.ID, output.Identifier, output.Number, output.UpdatedAt = "", "", 0, time.Time{}
		outputs = append(outputs, output)
	}
	if !reflect.DeepEqual(outputs[0], outputs[1]) {
		t.Fatalf("legacy and bounded retries differ\n%+v\n%+v", outputs[0], outputs[1])
	}
	if writeChainPolicy(t, view, workspace) != policy || view.WorkspaceMetadataDecodes() != 0 || view.metadataResidency.work.used != 0 {
		t.Fatal("bounded retry changed the policy copy, decoded the workspace or leaked work admission")
	}
}

func TestAPIKeyUseConfirmsBeforeWriteLock(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	peer := coldIncrementalReloadedView(t, f, ws)
	base := view.metadataResidency.logical[ws].Stamp()
	use := apiKeyUse{workspace: ws, keyID: "ci-key-1", at: time.Now().UTC()}
	if err := peer.writeAPIKeyUse(t.Context(), use); err != nil {
		t.Fatal(err)
	}
	final, err := readMetadataStamp(t.Context(), f.db, ws)
	if err != nil || final.revision != base.revision+1 {
		t.Fatal("key use revision", base, final, err)
	}
	checks := 0
	ctx := WithSQLStatementObserver(t.Context(), func(string) {
		checks++
		if !view.writeMu.TryLock() {
			t.Error("publication held the writer lock during SQL")
			return
		}
		view.writeMu.Unlock()
	})
	if err := view.publishBoundedAPIKeyUse(ctx, use, map[string]bool{"apiKeys": true}, base, final, &metadataCommitStamp{}); err != nil {
		t.Fatal(err)
	}
	want := 1
	if view.dialect == "sqlite" {
		want = 0
	}
	if got := view.metadataResidency.logical[ws].Stamp(); checks != want || got != final {
		t.Fatalf("checks=%d want %d installed=%v want %v", checks, want, got, final)
	}
}
