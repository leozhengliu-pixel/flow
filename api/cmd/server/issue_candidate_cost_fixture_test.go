package main

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Generate z in issue order, with separate Zipf draws for the 7,600 Latin
// and 400 Han words. Vary spelling and length independently of rank.
func candidateZipfText() func(int, bool) string {
	r := rand.New(rand.NewSource(42))
	latin := rand.NewZipf(r, 1.07, 3, 7599)
	han := rand.NewZipf(r, 1.07, 3, 399)
	words := []string{"check", "issue", "build", "error", "notes", "login", "query", "crash", "patch", "retry", "merge", "state", "launch", "delay", "setup", "reset"}
	const alphabet = "bcdfghjklmnpqrstvwxz"
	const vowels = "aeiou"
	seen := make(map[string]bool)
	for _, word := range words {
		seen[word] = true
	}
	for len(words) < 7600 {
		chars := make([]byte, 3+r.Intn(7))
		for i := range chars {
			if i%2 == 0 {
				chars[i] = alphabet[r.Intn(len(alphabet))]
			} else {
				chars[i] = vowels[r.Intn(len(vowels))]
			}
		}
		word := string(chars)
		if !seen[word] {
			words = append(words, word)
			seen[word] = true
		}
	}
	pairs := []string{"build error", "login retry", "merge patch", "query delay"}
	return func(size int, cjk bool) string {
		// Condition the last draws on fitting the exact field byte length.
		// A Han word takes six bytes. Finish with a Latin word if needed.
		var parts []string
		if !cjk && r.Intn(4) == 0 {
			pair := pairs[r.Intn(len(pairs))]
			parts = append(parts, pair)
			size -= len(pair) + 1
		}
		for {
			var word string
			if cjk && (size >= 10 || size == 6) {
				n := han.Uint64()
				word = string([]rune{rune(0x4e00 + n/20), rune(0x5000 + n%20)})
			} else {
				word = words[latin.Uint64()]
			}
			if size == len(word) {
				parts = append(parts, word)
				break
			}
			if size-len(word) >= 4 {
				parts = append(parts, word)
				size -= len(word) + 1
			}
		}
		return strings.Join(parts, " ")
	}
}

func seedCandidateCost(t *testing.T, ctx context.Context, f scalePlatformFixture, db scaleDB, corpus string) {
	t.Helper()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ws := f.data.Workspace
	teams := slices.Clone(f.data.Teams[:1])
	for i := 1; i < 30; i++ {
		teams = append(teams, domain.Team{ID: fmt.Sprintf("team_%d", i), Key: fmt.Sprintf("T%02d", i), Name: fmt.Sprintf("Product %d", i), Private: i >= 27, CreatedAt: &now})
	}
	personalCheck(t, f.repository.MutateWorkspace(workspaceFixtureContext(ctx), ws.URLKey, "test.candidate_cost", "", nil, func(d *domain.Bootstrap) error {
		d.Teams = teams
		if d.TeamSettings == nil {
			d.TeamSettings = map[string]domain.TeamSettings{}
		}
		for _, team := range teams[1:] {
			settings := domain.TeamSettings{TeamID: team.ID}
			if team.Private {
				settings.Access = "private"
			}
			d.TeamSettings[team.ID] = settings
		}
		return nil
	}))
	topics := []string{"Launch checklist", "Rendering layout", "Filter results", "Export reports", "Billing address", "Update preferences", "Review changes", "Schedule reminders"}
	draw := candidateZipfText()
	var batch []domain.Issue
	var bytes, cjkTitles int
	for i := range 20000 {
		team, round := teams[i%30], i/30
		title := fmt.Sprintf("%s for milestone %d", topics[(round+i%30)%len(topics)], i)
		if i < 2 {
			title = "Launch checklist for mobile onboarding"
		}
		body := "Check the release notes and confirm the rollout schedule."
		if corpus == "z" {
			cjk := (i+round)%10 == 9
			if cjk {
				cjkTitles++
			}
			zTitle, zBody := draw(len(title), cjk), draw(len(body), false)
			if len(zTitle) != len(title) || len(zBody) != len(body) {
				t.Fatal("unequal corpus lengths")
			}
			title, body = zTitle, zBody
		}
		bytes += len(title) + len(body)
		created := now.Add(-time.Duration(i+100) * time.Minute)
		item := domain.Issue{ID: fmt.Sprintf("issue_%d", i), Number: i + 1, Identifier: fmt.Sprintf("%s-%d", team.Key, i+1), Version: 1, Team: team,
			State: f.data.States[round%len(f.data.States)], Title: title, Description: body, Creator: f.data.Viewer,
			Priority: round % 5, SortOrder: float64(i), CreatedAt: created, UpdatedAt: created.Add(30 * time.Minute)}
		if round%17 == 16 {
			item.ArchivedAt = &item.UpdatedAt
		}
		if team.Private && round%6 == 0 && round < 600 {
			item.Permissions = []domain.IssuePermission{{ID: "share_" + item.ID, IssueID: item.ID, SubjectType: "workspace", SubjectID: ws.ID, Role: "viewer", CreatedAt: now, UpdatedAt: now}}
		}
		batch = append(batch, item)
		if len(batch) == 500 {
			personalCheck(t, f.repository.ImportIssues(ctx, ws.URLKey, batch))
			batch = batch[:0]
		}
	}
	for table, want := range map[string]int{"issue_records": 20000, "issue_search_documents": 20000, "issue_permission_records": 300} {
		var got int
		personalCheck(t, db.QueryRowContext(ctx, db.rebind("SELECT COUNT(*) FROM "+table+" WHERE workspace_key=?"), ws.URLKey).Scan(&got))
		if got != want {
			t.Fatalf("%s count %d, want %d", table, got, want)
		}
	}
	if corpus == "z" && cjkTitles != 2000 {
		t.Fatalf("CJK titles=%d", cjkTitles)
	}
	t.Logf("db=%s corpus=%s text_bytes=%d cjk_titles=%d", db.driver, corpus, bytes, cjkTitles)
	if db.driver == "mysql" {
		rows, err := db.QueryContext(ctx, "ANALYZE TABLE issue_records, issue_search_documents, issue_permission_records")
		personalCheck(t, err)
		defer rows.Close()
		for rows.Next() {
			var table, op, kind, message string
			personalCheck(t, rows.Scan(&table, &op, &kind, &message))
			if kind == "error" || (kind == "status" && message != "OK") {
				t.Fatalf("analyze %s: %s", table, message)
			}
		}
		personalCheck(t, rows.Err())
	} else {
		_, err := db.ExecContext(ctx, "ANALYZE")
		personalCheck(t, err)
	}
}

// Capture at the driver, after placeholder numbering and index hints. Use
// the real handlers' term expansion, visibility and projection, including
// the store's cap on the larger triage request.
func candidateCaller(t *testing.T, ctx context.Context, f scalePlatformFixture, user domain.User, caller string, pools []*sql.DB, label string) candidateStatement {
	t.Helper()
	trace := &candidateTrace{}
	ctx = context.WithValue(ctx, candidateTraceKey{}, trace)
	const path = "/api/issue-records/issue_0/similar?limit=5"
	r := httptest.NewRequestWithContext(ctx, "GET", path, nil)
	r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
	r.SetPathValue("id", "issue_0")
	r = r.WithContext(context.WithValue(ctx, authUserContextKey{}, user))
	s := f.service
	wait := candidatePoolWait(pools)
	start := time.Now()
	switch caller {
	case "similar":
		w := httptest.NewRecorder()
		s.getIssueRecordSimilar(w, r)
		if w.Code != 200 {
			t.Fatalf("similar HTTP %d", w.Code)
		}
	case "semantic":
		r.URL.Path = "/api/search/semantic"
		r.URL.RawQuery = "q=launch+bug&sort=relevance&includeArchived=false&limit=40"
		_, q, err := s.searchQuery(r)
		personalCheck(t, err)
		terms := semanticTerms(r.URL.Query().Get("q"))
		q.CandidateCaller = store.SemanticCandidates
		personalCheck(t, s.store.SearchIssueCandidateTerms(ctx, q, terms, nil, min(max(q.Limit*4, 40), 200), func(domain.Issue) error { return nil }))
	case "triage":
		_, q, err := s.issueRecordsQuery(r)
		personalCheck(t, err)
		// The full title plus seven tokens. Keep a split Boolean phrase
		// in the mix without turning its required parts into global terms.
		item := domain.Issue{Title: "Launch checklist mobile onboarding build error retry for the updated application", Description: "Reproduce on mobile"}
		personalCheck(t, s.triageCandidateIssuesVisit(ctx, &item, q, func(domain.Issue) error { return nil }))
	}
	wall := time.Since(start)
	wait = candidatePoolWait(pools) - wait
	// Driver time includes row fetches. Only similar runs the whole handler.
	t.Logf("%s wall_us=%d candidate_sql_us=%d other_sql_us=%d pool_wait_us=%d outside_sql_us=%d statements=%d", label, wall.Microseconds(), trace.candidate.Microseconds(), trace.other.Microseconds(), wait.Microseconds(), (wall - trace.candidate - trace.other - wait).Microseconds(), trace.statements)
	if trace.captures != 1 {
		t.Fatalf("%s captured %d candidate statements", label, trace.captures)
	}
	return trace.statement
}

func candidateReader(t *testing.T, ctx context.Context, f scalePlatformFixture, role string) domain.User {
	t.Helper()
	ws := f.data.Workspace
	_, user := platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, "Reader "+role, idgen.New("reader-")+"@example.test")
	invite, err := f.repository.Invite(ctx, ws.ID, f.data.Viewer.ID, user.Email, role, []string{f.data.Teams[0].ID})
	personalCheck(t, err)
	_, err = f.repository.AcceptInvitation(ctx, invite.Token, user.ID)
	personalCheck(t, err)
	return user
}
