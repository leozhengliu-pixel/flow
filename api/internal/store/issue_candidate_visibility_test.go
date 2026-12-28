package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Keep the per-term visibility query as an independent ordering reference.
// SQLite's single-phrase queries also serve as the reference for its FTS OR.
func candidateIDsByBranch(t *testing.T, s *SQLiteStore, q IssueRecordQuery, terms []string, limit int) []string {
	t.Helper()
	prefix, args := issueAccessCTE(q)
	outer := q
	if q.Access != nil {
		access := *q.Access
		access.Admin = true
		outer.Access = &access
	}
	where, values, err := issueRecordWhere(s.dialect, outer)
	if err != nil {
		t.Fatal(err)
	}
	args = append(args, values...)
	var branches []string
	for _, term := range normalizeSearchTerms(terms) {
		hit, binds := s.issueTextSelection(q.Workspace, term)
		if q.Access != nil && !q.Access.Admin {
			hit, binds = s.issueTextVisibleSelection(q, hit, binds)
		}
		branches = append(branches, hit)
		args = append(args, binds...)
	}
	order := "CASE WHEN i.identifier=? THEN 0 ELSE 2 END,i.updated_at DESC,i.id"
	if q.Sort == "title" {
		order = "LOWER(i.title) ASC,i.id"
	} else {
		args = append(args, terms[0])
	}
	query := prefix + "SELECT i.id FROM issue_records i WHERE " + where + " AND i.id IN (" + strings.Join(branches, " UNION ") + ") ORDER BY " + order + " LIMIT ?"
	rows, err := s.db.QueryContext(t.Context(), query, append(args, limit)...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func checkCandidateBranches(t *testing.T, s *SQLiteStore, q IssueRecordQuery, words []string, query string, args []any) {
	t.Helper()
	const join = " JOIN issue_records vis"
	visible := q.Access != nil && !q.Access.Admin
	var branches, joins, matches int
	group := false
	for _, word := range normalizeSearchTerms(words) {
		switch {
		case s.dialect == "postgres" && utf8.RuneCountInString(word) >= 3:
			group = true
			continue
		case s.dialect == "mysql" && utf8.RuneCountInString(word) >= 2:
			matches++
			phrase := mysqlBooleanPhrase(word)
			if !slices.Contains(args, any(phrase)) {
				t.Errorf("missing separate MATCH parameter for %q", word)
			}
			if q.CandidateCaller != SimilarCandidates && !strings.HasPrefix(phrase, "+") {
				group = true
				branches++
				continue
			}
		}
		branches++
		if visible {
			joins++
			hit, binds := s.issueTextSelection(q.Workspace, word)
			branch, _ := s.issueTextVisibleSelection(q, hit, binds)
			if !strings.Contains(query, branch) {
				t.Errorf("missing branch visibility for %q", word)
			}
		}
	}
	if group {
		if s.dialect == "postgres" {
			branches++
		}
		if visible {
			joins++
		}
	}
	for part, want := range map[string]int{"FROM issue_search_documents s": branches, join: joins, "MATCH(s.content)": matches} {
		if got := strings.Count(query, part); got != want {
			t.Errorf("%q: %d occurrences of %q, want %d", words, got, part, want)
		}
	}
}

func TestIssueCandidateVisibilityDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, public := f.data.Workspace, f.data.Teams[0]
	private := domain.Team{ID: idgen.New("private-"), Key: "PRI", Name: "Private", Private: true}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	prefix := idgen.New("candidate-")
	issue := func(i int, team domain.Team, title string) domain.Issue {
		return domain.Issue{ID: fmt.Sprintf("%s%04d", prefix, i), Number: 30000 + i, Version: 1,
			Identifier: fmt.Sprintf("%s-%d", team.Key, 30000+i), Title: title, Team: team,
			State: f.data.States[0], Creator: f.data.Viewer, CreatedAt: at, UpdatedAt: at}
	}
	long := strings.Repeat("kestrel ", 9) + "terminal"
	items := []domain.Issue{
		issue(1, public, "Kestrel Nimbus"), issue(2, public, "Nimbus"),
		issue(3, private, "Kestrel"), issue(4, private, "Nimbus"),
		issue(5, public, "Kestrel Nimbus"), issue(6, public, long),
		issue(7, public, "literal!_%"), issue(8, public, "東京駅"),
		issue(9, public, "中文搜索测试"), issue(10, public, `"+gold -silver" path\file`),
		issue(11, public, "mint mint rose"), issue(12, public, "blue gold mint rose jade navy ruby gray"),
	}
	items[2].Permissions = []domain.IssuePermission{{ID: idgen.New("share-"), IssueID: items[2].ID, SubjectType: "user", SubjectID: f.data.Viewer.ID, Role: "viewer", CreatedAt: at, UpdatedAt: at}}
	items[3].ParentID = &items[2].ID
	if err := f.ImportIssues(t.Context(), ws.URLKey, items); err != nil {
		t.Fatal(err)
	}
	// Wait for the imported split phrase before comparing independent reads.
	// Keep the probe outside the statement observer and exercise each query once.
	if f.dialect == "mysql" {
		for attempt := 1; ; attempt++ {
			var id string
			err := f.db.QueryRowContext(t.Context(), issueTextDocuments+mysqlMetadataTermMatch+" AND s.issue_id=?", ws.URLKey, mysqlBooleanPhrase(long), items[5].ID).Scan(&id)
			if err == nil {
				break
			}
			if !errors.Is(err, sql.ErrNoRows) || attempt == 20 {
				t.Fatalf("imported split phrase after %d probes: %v", attempt, err)
			}
			select {
			case <-t.Context().Done():
				t.Fatal(t.Context().Err())
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	policy := domain.Bootstrap{Workspace: ws, Teams: []domain.Team{public, private}, Viewer: f.data.Viewer,
		TeamMembers: []domain.TeamMember{{TeamID: public.ID, UserID: f.data.Viewer.ID, Role: "member"}}}
	scope := func(role string) IssueRecordQuery {
		viewer := policy
		if role == "app" {
			viewer.Viewer.Active, viewer.Viewer.App, viewer.Viewer.AppTeamIDs = true, true, []string{public.ID}
		}
		access := issueAccessFromPolicy(viewer, viewer.Viewer.ID, role)
		return IssueRecordQuery{Workspace: ws.URLKey, Access: &access}
	}
	member := scope("member")
	terms := []string{items[4].Identifier, "Kestrel", "Nimbus", " Nimbus "}
	read := func(t *testing.T, q IssueRecordQuery, words []string, limit int) ([]string, int) {
		t.Helper()
		var got []string
		var candidate string
		var params []any
		total, searches := 0, 0
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(sql string, args []any) {
			total++
			if strings.Contains(sql, "issue_search_documents") {
				candidate, params = sql, slices.Clone(args)
				searches++
			}
		})
		err := f.SearchIssueCandidateTerms(ctx, q, words, nil, limit, func(item domain.Issue) error {
			got = append(got, item.ID)
			return nil
		})
		if err != nil || searches != 1 {
			t.Fatalf("candidate statements=%d total=%d err=%v", searches, total, err)
		}
		if f.dialect != "sqlite" {
			checkCandidateBranches(t, f.SQLiteStore, q, words, candidate, params)
		} else if slices.Equal(words, terms) && strings.Count(candidate, "issue_search_fts MATCH") != 1 {
			t.Error("expected one combined trigram search")
		}
		want := candidateIDsByBranch(t, f.SQLiteStore, q, words, limit)
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, per-branch order %v", got, want)
		}
		return got, total
	}
	before, statements := read(t, member, terms, 3)
	if !slices.Equal(before, []string{items[4].ID, items[0].ID, items[1].ID}) {
		t.Fatalf("identifier and tie order %v", before)
	}
	hidden := make([]domain.Issue, 501)
	for i := range hidden {
		hidden[i] = issue(100+i, private, "AAA Kestrel Nimbus")
		hidden[i].UpdatedAt = at.Add(time.Hour)
	}
	if err := f.ImportIssues(t.Context(), ws.URLKey, hidden); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"member", "admin", "owner", "guest", "app"} {
		t.Run(role, func(t *testing.T) {
			q := scope(role)
			got, count := read(t, q, terms, 3)
			if !slices.Equal(got, before) || count != statements {
				t.Fatalf("got %v in %d statements, want %v in %d", got, count, before, statements)
			}
			got, _ = read(t, q, terms, 100)
			if !slices.Equal(got, []string{items[4].ID, items[0].ID, items[1].ID, items[2].ID, items[3].ID, items[5].ID}) {
				t.Fatalf("short page with shared parent and child %v", got)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		caller IssueCandidateCaller
	}{
		{"semantic", SemanticCandidates},
		{"triage", TriageCandidates},
		{"similar", SimilarCandidates},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := member
			q.CandidateCaller = tc.caller
			got, _ := read(t, q, terms, 3)
			if !slices.Equal(got, before) {
				t.Fatalf("ordered candidates %v, want %v", got, before)
			}
		})
	}
	firstHidden := []string{hidden[0].Identifier, "Kestrel", "Nimbus"}
	firstVisible := []string{items[0].ID, items[1].ID, items[2].ID}
	if got, _ := read(t, member, firstHidden, 3); !slices.Equal(got, firstVisible) {
		t.Fatalf("first visible ties %v", got)
	}
	if got, _ := read(t, member, []string{"AAA Kestrel Nimbus", hidden[0].Identifier}, 3); len(got) != 0 {
		t.Fatalf("expected no visible matches, got %v", got)
	}
	t.Run("bounded", func(t *testing.T) {
		view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), ws.URLKey)
		if err != nil {
			t.Fatal(err)
		}
		defer view.releaseMetadataLogicalSources()
		source, err := view.BeginIssueSuggestionCandidates(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer source.Close()
		baseline := view.MetadataWorkUsedForTesting()
		words := slices.Clone(firstHidden)
		for len(words) < 32 {
			words = append(words, fmt.Sprintf("absentword%02d", len(words)))
		}
		for _, stop := range []bool{false, true} {
			var got []string
			var searches, bodies int
			ctx, cancel := context.WithCancel(source.Context(t.Context()))
			ctx = WithSQLStatementObserver(ctx, func(sql string) {
				if strings.Contains(sql, "issue_search_documents") {
					searches++
				}
				if strings.Contains(sql, "output.list_data ELSE NULL END") {
					bodies++
					if stop {
						cancel()
					}
				}
			})
			err := view.SearchIssueCandidateTerms(ctx, member, words, nil, 3, func(item domain.Issue) error {
				got = append(got, item.ID)
				return nil
			})
			cancel()
			// SQLite carries the rowids from preflight into the body query.
			wantSearches := 2
			if f.dialect == "sqlite" {
				wantSearches = 1
			}
			if searches != wantSearches || bodies != 1 || view.MetadataWorkUsedForTesting() != baseline {
				t.Fatalf("cancel=%t searches=%d bodies=%d work=%d baseline=%d err=%v", stop, searches, bodies, view.MetadataWorkUsedForTesting(), baseline, err)
			}
			if stop {
				if !errors.Is(err, context.Canceled) || len(got) != 0 {
					t.Fatalf("canceled body query returned %v, err=%v", got, err)
				}
			} else if err != nil || !slices.Equal(got, firstVisible) {
				t.Fatalf("bounded order %v, err=%v", got, err)
			}
		}
	})
	key := member
	key.AllowedTeamIDs = []string{public.ID}
	if got, _ := read(t, key, terms, 100); !slices.Equal(got, []string{items[4].ID, items[0].ID, items[1].ID, items[5].ID}) {
		t.Fatalf("team-limited page %v", got)
	}
	key.AllowedTeamIDs = []string{}
	read(t, key, terms, 3)
	app := scope("app")
	app.AllowedTeamIDs, app.AllowedTeamsAppKey = []string{public.ID}, true
	read(t, app, terms, 3)
	title := member
	title.Sort, title.Direction = "title", "asc"
	read(t, title, []string{long, "Nimbus", "東京", "!", "!_%", `"absent"`}, 100)
	read(t, member, []string{`""`, `" " ""`}, 100)
	for _, tc := range []struct {
		name  string
		words []string
	}{
		{"common words", strings.Fields("blue gold mint rose jade navy ruby gray")},
		{"Chinese", []string{"中文搜索", "测试", "搜索测试"}},
		{"empty parts", []string{`""`, `" " ""`, "a b", "the", "中文搜索"}},
		{"quoted operators", []string{`"+gold -silver"`, `"~gold*"`, "中文搜索"}},
		{"backslash", []string{`path\file`, "中文搜索"}},
		{"repeated", []string{"mint mint", "mint", "mint", " mint ", "MINT", "中文搜索"}},
		{"mixed", []string{"中文搜索", "!", long, "東京", "mint", "中"}},
		{"short only", []string{"中", "!"}},
		{"required only", []string{long}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := read(t, member, tc.words, 100)
			if len(got) == 0 {
				t.Fatal("expected a visible match")
			}
		})
	}
	read(t, member, []string{"absentquartz", "absentzircon"}, 5)
	all := member
	all.Access = &IssueRecordAccess{Admin: true}
	if got, _ := read(t, all, terms, 3); !slices.Equal(got, []string{items[4].ID, hidden[0].ID, hidden[1].ID}) {
		t.Fatalf("unrestricted order %v", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = WithSQLStatementObserver(ctx, func(sql string) {
		if strings.Contains(sql, "issue_search_documents") {
			cancel()
		}
	})
	err := f.SearchIssueCandidateTerms(ctx, member, terms, nil, 3, func(domain.Issue) error {
		t.Fatal("visitor called after cancellation")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}
