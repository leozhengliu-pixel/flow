package main

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Application capture probes, locks and rereads the document, then writes its version, dirty key and pending event.
func documentCaptureStatementDelta(t *testing.T, repo *store.SQLiteStore) int {
	t.Helper()
	if repo.RecordJournalCapture() != store.RecordJournalCaptureApplication {
		return 0
	}
	status, err := repo.RecordJournalCaptureStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if status.TriggersRecorded {
		return 6
	}
	return 6 - 2 // No active transaction delete or session variable reset.
}

// Count only the request under test, including its first directory load.
// A second request or a peer can commit between preparation and locking.
func TestDocumentSaveStatements(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	peer := openScaleServerTestStore(t, config)
	repo := openScaleServerTestStore(t, config)
	// The peer writes independently, so publication must verify the committed stamp.
	repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
		return apply()
	}))
	f := resourceAccessScaleFixture(t, repo)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Before", "teamIds": []string{team}}, ws, http.StatusCreated)
	other := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Other", "teamIds": []string{team}}, ws, http.StatusCreated)
	target := documentSaves{f.admin, f.host, ws, "/api/documents/" + doc.ID}
	second := documentSaves{f.admin, f.host, ws, "/api/documents/" + other.ID}
	session, _ := target.session(f.admin)
	secret := scaleKey(t, f, []string{"read", "write"}, []string{team})
	// Three empty discussion selections need only their counts (expected, not run).
	// MySQL and PostgreSQL read a browser session with its account.
	sessionTitle, sessionText, keyTitle, keyText := 36, 41, 31, 36
	switch config.Driver {
	case "mysql":
		sessionTitle, sessionText, keyTitle, keyText = 62, 67, 58, 63
	case "postgres", "postgresql":
		sessionTitle, sessionText, keyTitle, keyText = 52, 57, 48, 53
	}
	captureDelta := documentCaptureStatementDelta(t, repo)
	memberDirectories.Delete(directoryCacheKey(f.repository, f.data.Workspace.ID))
	for _, save := range []struct {
		field string
		key   bool
		want  int
	}{
		{"title", false, sessionTitle}, {"content", false, sessionText},
		{"title", true, keyTitle}, {"content", true, keyText},
	} {
		sign := session
		if save.key {
			sign = signedByKey(secret)
		}
		for i := range 6 {
			value := strconv.FormatBool(save.key) + strconv.Itoa(i)
			body := `{"` + save.field + `":"` + value + `"}`
			var statements []string
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				statements = append(statements, strings.Join(strings.Fields(q), " "))
			})
			attempts := 0
			local, remote := i == 4, i == 5
			if remote {
				if err := peer.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
			}
			before := store.ResidentWriteStatsForTesting()
			restore := store.SetResidentWriteBeforeCommitForTesting(func() {
				attempts++
				if remote && attempts == 1 {
					language := "zh"
					if save.field == "content" {
						language = "en"
					}
					user := f.data.Viewer.ID
					if err := peer.MutateUserSettings(t.Context(), ws, user, map[string]string{"language": language}, func(data *domain.Bootstrap) error {
						settings := data.UserSettings[user]
						settings.UserID, settings.Language = user, language
						data.UserSettings[user] = settings
						return nil
					}); err != nil {
						t.Error(err)
					}
				}
				if local && attempts == 1 {
					if w := second.save(t.Context(), session, `{"title":"`+save.field+value+`"}`); w.Code != http.StatusOK {
						t.Errorf("second save: %d %s", w.Code, w.Body)
					}
				}
			})
			w := target.save(ctx, sign, body)
			restore()
			if w.Code != http.StatusOK {
				t.Fatalf("%s save, key %t: %d %s", save.field, save.key, w.Code, w.Body)
			}
			after := store.ResidentWriteStatsForTesting()
			want, prepared := save.want+captureDelta, 1
			if captureDelta != 0 && !save.key {
				want++ // Only trigger capture can reuse the versioned session duration at commit.
			}
			if i == 0 && !save.key && save.field == "title" {
				want += 2 // ListMembers and ListTeamMembers on the first directory load.
			}
			if local {
				prepared++
			}
			countOK := len(statements) == want
			if local || remote {
				// A moved revision adds a catalog probe, a sum and the second
				// half of the link check, plus one resolution for a
				// reference the catalog cannot prove.
				extra, locks := 3, 0
				for _, q := range statements {
					if strings.Contains(q, "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND (") {
						extra = 4
					}
					if strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records ") && strings.Contains(q, " AND field=? AND record_key IN (") {
						locks++
					}
				}
				wantLocks := 1
				if _, ok := f.data.TeamSettings[team]; ok {
					wantLocks++
				}
				countOK = locks == wantLocks && len(statements) <= want+extra
			}
			if used := after["installed-copy.used"] - before["installed-copy.used"]; !countOK || attempts != prepared || used != int64(prepared) || after["fellBack"] != before["fellBack"] {
				t.Errorf("%s save %d, key %t: %d statements (baseline %d), %d preparations, %d from copy:\n%s", save.field, i, save.key, len(statements), want, attempts, used, strings.Join(statements, "\n"))
			}
			// Keep peer refresh and queued key activity out of the next save.
			if remote {
				if err := f.repository.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.resources.repo.DrainCredentialActivity(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
}
