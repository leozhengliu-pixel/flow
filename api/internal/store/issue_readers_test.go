package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Every write that hands its callback the former members also hands it the
// readers of an issue, or is named here with the reason why it cannot notify
// about one. Without the hook a notification reaches nobody.
func TestIssueWritersOfferIssueReaders(t *testing.T) {
	without := map[string]string{
		"comment_action_record.go":    "proposed assignees only, no notifications",
		"workflow_notify_write.go":    "scheduled notification without a resource",
		"bounded_record_mutation.go":  "one workspace record",
		"metadata_ordinal_profile.go": "order of workspace records",
		"project_reminder_query.go":   "reminders about a project",
		"project_small_write.go":      "project fields",
		"resident_project_write.go":   "project fields",
		"scoped_record_mutation.go":   "one workspace record",
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := []string{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		former, readers := 0, 0
		for line := range strings.Lines(string(raw)) {
			target, value, assigned := strings.Cut(line, " = ")
			if !assigned || strings.HasPrefix(strings.TrimSpace(value), "nil") || strings.HasPrefix(strings.TrimSpace(value), "originalViewerRole") {
				continue
			}
			if strings.Contains(target, ".FormerMembers") {
				former++
			}
			if strings.Contains(target, ".IssueReaders") {
				readers++
			}
		}
		if former == 0 {
			continue
		}
		if _, exempt := without[file]; exempt {
			found = append(found, file)
			if readers != 0 {
				t.Errorf("%s offers the readers now: remove it from the exceptions", file)
			}
		} else if readers == 0 {
			t.Errorf("%s sets FormerMembers without IssueReaders", file)
		}
	}
	if len(found) != len(without) {
		t.Errorf("exceptions %v, found %v", without, slices.Sorted(slices.Values(found)))
	}
}

// More people than a database takes values in one statement are read in
// portions, and only the workspace's own members are among the readers.
func TestIssueReadersOfManyPeople(t *testing.T) {
	for name, open := range loopAppendStoreOpeners(t) {
		t.Run(name, func(t *testing.T) {
			repo := open()
			t.Cleanup(func() { repo.Close() })
			f := newRemovalCleanupFixture(t, repo, 1, 1)
			member := domain.User{ID: f.people[0]}
			people := []domain.User{member, member}
			for index := range 70000 {
				people = append(people, domain.User{ID: fmt.Sprintf("nobody-%d", index)})
			}
			issue := domain.Issue{ID: "asked", Team: f.data.Teams[0], Permissions: []domain.IssuePermission{{SubjectType: "workspace", Role: "viewer"}}}
			lookup := repo.newIssueReadersLookup(t.Context(), repo.db, f.data.Workspace.URLKey, f.data)
			if readers := lookup.readers(issue, people); lookup.err != nil || len(readers) != 1 || !readers[member.ID] {
				t.Fatalf("%d readers, want the member alone: %v", len(readers), lookup.err)
			}
		})
	}
}

// A server without sign-in opens every issue but those of an archived team.
func TestIssueReadersWithoutSignIn(t *testing.T) {
	archived := time.Now()
	data := domain.Bootstrap{Teams: []domain.Team{{ID: "private", Private: true}, {ID: "archived", ArchivedAt: &archived}}}
	repo := &SQLiteStore{}
	repo.SetSignInOff()
	lookup := repo.newIssueReadersLookup(t.Context(), nil, "workspace", data)
	for team, want := range map[string]bool{"private": true, "archived": false, "": true} {
		if got := lookup.readers(domain.Issue{Team: domain.Team{ID: team}}, []domain.User{{ID: "anybody"}})["anybody"]; got != want || lookup.err != nil {
			t.Errorf("team %q: %t, want %t: %v", team, got, want, lookup.err)
		}
	}
}

// A database that another connection holds is reported as busy, which a
// client may wait for.
func TestIssueReadersReportABusyDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.db")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		db.SetMaxOpenConns(1)
		return db
	}
	holder, reader := open(), open()
	for _, statement := range []string{`CREATE TABLE held(id INTEGER)`, `BEGIN EXCLUSIVE`} {
		if _, err := holder.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	lookup := (&SQLiteStore{}).newIssueReadersLookup(t.Context(), reader, "workspace", domain.Bootstrap{})
	if readers := lookup.readers(domain.Issue{}, []domain.User{{ID: "somebody"}}); len(readers) != 0 || !sqliteBusy(lookup.err) || !errors.Is(lookup.err, ErrDatabaseWriteBusy) {
		t.Errorf("%d readers from a held database: %v", len(readers), lookup.err)
	}
}
