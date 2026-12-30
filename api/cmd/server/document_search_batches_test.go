package main

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

type documentBatchPage struct {
	Results    []semanticResult
	Facets     map[string][]domain.SemanticSearchFacet
	Total      int
	HasMore    bool
	NextCursor string
}

func TestSemanticDocumentBatchResults(t *testing.T) {
	useProductionAggregateLookups(t)
	enableLocalStoreShadowTest(t)
	cfg := metadataPrepareDatabase(t)
	counts := []int{0, 1, 63, 64, 65, 128, 191, 192, 193, 300}
	token := func(n int) string { return fmt.Sprintf("nectar%03dseed", n) }
	at := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	var allowed []string
	f := seedReferenceRows(t, 1, 1, 3, referenceSeedOptions{config: &cfg,
		beforeServe: func(repo *store.SQLiteStore) { candidatePools(repo, cfg.Driver) },
		editIssue: func(_ int, issue *domain.Issue, _ []domain.User) {
			issue.Title, issue.UpdatedAt = "Mulberry", at
		},
		afterProjects: func(d *domain.Bootstrap) {
			const closed = "closed-orchard"
			d.Teams = append(d.Teams, domain.Team{ID: closed, Key: "CLO", Name: "Closed orchard", Private: true})
			if d.TeamSettings == nil {
				d.TeamSettings = map[string]domain.TeamSettings{}
			}
			d.TeamSettings[closed] = domain.TeamSettings{TeamID: closed, Access: "private"}
			d.Projects[0].TeamIDs = []string{closed}
			for i := range 300 {
				id := fmt.Sprintf("fruit-%03d", i)
				doc := domain.Document{ID: id, SlugID: id, Title: "Mulberry", Version: 1, Creator: d.Viewer, CreatedAt: at, UpdatedAt: at}
				for _, n := range counts {
					if i < n {
						doc.Content += " " + token(n)
					}
				}
				// Each term alone matches some records. Repeated matches
				// cross both chunk boundaries and affect the final ranking.
				if i%3 != 0 {
					doc.Title += " Apricot"
				}
				if i%3 != 1 {
					doc.Content += " quince"
				}
				if i == 159 {
					doc.Title += " Apricot Quince"
				}
				d.Documents = append(d.Documents, doc)

				doc.ID = fmt.Sprintf("grove-%03d", i)
				doc.SlugID, doc.Title, doc.Content = doc.ID, "Sycamore", "magnolia"
				j := i % 64
				if j < 4 || j >= 30 && j < 34 || j >= 60 {
					switch j % 4 {
					case 0:
						doc.TeamIDs = []string{closed}
					case 1:
						doc.Permissions = []domain.DocumentPermission{{SubjectType: "user", SubjectID: d.Viewer.ID, Role: "viewer"}}
					case 2:
						doc.Restricted = true
					case 3:
						doc.ProjectIDs = []string{d.Projects[0].ID}
						doc.InheritedTeamIDs = domain.InheritedDocumentTeams("", doc.ProjectIDs, d.Projects, d.Teams)
					}
				} else {
					allowed = append(allowed, doc.ID)
				}
				d.Documents = append(d.Documents, doc)
			}
			slices.Reverse(d.Documents)
		},
	})
	f.resources.users, f.resources.workspaces = nil, nil
	read := func(t *testing.T, query, types, order, cursor string) (documentBatchPage, int) {
		t.Helper()
		path := "/api/search/semantic?limit=40&types=" + types + "&sort=" + order + "&q=" + url.QueryEscape(query) + "&cursor=" + url.QueryEscape(cursor)
		r := f.request(t, http.MethodGet, path, nil)
		pages := 0
		ctx := r.Context()
		table := "metadata_catalog"
		if order == "updatedAt" {
			table = "workspace_metadata_records"
			ctx = context.WithValue(ctx, candidateTraceKey{}, &candidateTrace{omitSearchCatalog: true})
		}
		ctx = store.WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, table) && strings.Contains(q, " AS sort_value") {
				pages++
			}
		})
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
		if w.Code != http.StatusOK {
			t.Fatalf("search %s status %d", order, w.Code)
		}
		var page documentBatchPage
		personalCheck(t, json.Unmarshal(w.Body.Bytes(), &page))
		return page, pages
	}
	// Hide catalog coverage on the reference request to force the canonical
	// 64-row walk. All timestamps tie, so updatedAt preserves score order.
	check := func(query, types string, total, oldPages int) []string {
		t.Helper()
		var ids []string
		cursor := ""
		for offset := 0; ; offset += 40 {
			want, refPages := read(t, query, types, "updatedAt", cursor)
			got, pages := read(t, query, types, "relevance", cursor)
			if oldPages == -1 && refPages <= 1 {
				oldPages = refPages
			}
			if refPages != oldPages || !reflect.DeepEqual(got, want) || got.Total != total || len(got.Results) != min(40, total-offset) || got.HasMore != (offset+40 < total) || got.HasMore != (got.NextCursor != "") {
				t.Fatalf("%s offset %d reference pages=%d/%d total=%d/%d equal=%t", query, offset, refPages, oldPages, got.Total, total, reflect.DeepEqual(got, want))
			}
			if types == "document,issue" && (len(got.Facets["team"]) != 1 || len(got.Facets["status"]) != 1) {
				t.Fatal("missing issue facets")
			}
			wantPages := oldPages
			if len(semanticTerms(query)) > 1 {
				wantPages = 1
				if oldPages > 3 {
					wantPages += 1 + oldPages - 3 // ordered keys, then remaining shells
				}
			}
			if pages != wantPages {
				t.Errorf("%s offset %d pages=%d want %d", query, offset, pages, wantPages)
			}
			for _, item := range got.Results {
				ids = append(ids, item.ID)
			}
			if !got.HasMore {
				break
			}
			cursor = got.NextCursor
		}
		return ids
	}
	for _, n := range counts {
		for _, suffix := range []string{"", " absentblossom", " absentblossom missingpetal"} {
			pages := min(n/64+1, 3)
			if n == 0 && suffix == "" {
				// A shared single-term lookup can prove an empty hit set.
				pages = -1
			}
			ids := check(token(n)+suffix, "document", min(n, 160), pages)
			for i, id := range ids {
				if id != fmt.Sprintf("fruit-%03d", i) {
					t.Fatalf("%d hits: tie %d=%s", n, i, id)
				}
			}
		}
	}
	check("apricot quince mulberry", "document", 160, 3)
	check("mulberry absentblossom", "document,issue", 161, 3)
	ids := check("apricot quince", "document", 160, 3)
	if !slices.Contains(ids[:40], "fruit-159") {
		t.Fatal("lost late title match")
	}
	if got := check("sycamore magnolia", "document", 160, 4); !slices.Equal(got, allowed[:160]) {
		t.Fatal("visible documents or continuation order changed")
	}

	// Force database/sql to report a Scan error on the 65th document.
	policy, access, err := f.repository.IssueQueryAccess(t.Context(), f.data.Workspace.URLKey, f.viewer.ID)
	personalCheck(t, err)
	req := store.SearchMetadataQuery{
		Scope: store.IssueRecordQuery{Workspace: f.data.Workspace.URLKey, Access: &access}, Types: map[string]bool{"document": true},
		Terms: []string{"apricot", "quince"}, Limit: 160, SkipSharedCache: true,
	}
	trace := &candidateTrace{nullDocumentKeyAt: 65}
	ctx := context.WithValue(t.Context(), candidateTraceKey{}, trace)
	_, err = f.repository.SearchMetadata(ctx, policy, req)
	if err == nil || !strings.Contains(err.Error(), "Scan error") || trace.nullDocumentKeyAt != 0 {
		t.Fatalf("second chunk scan: %v", err)
	}
	// The driver reports fetched rows at Close. Check this before the
	// first visibility pass, including the two chunks still to decode.
	closed, chunks := 0, 0
	trace = &candidateTrace{observe: func(q string, _ time.Duration, _, rows int) {
		if strings.Contains(q, "metadata_catalog) matching_records") {
			closed += rows
		}
	}}
	ctx = store.WithSearchMetadataTiming(context.WithValue(t.Context(), candidateTraceKey{}, trace), func(phase string, _ time.Duration) {
		if phase == "visibility" {
			chunks++
			if closed != 192 {
				t.Errorf("visibility pass %d after closing %d rows", chunks, closed)
			}
		}
	})
	if _, err := f.repository.SearchMetadata(ctx, policy, req); err != nil || chunks != 3 {
		t.Fatalf("visibility passes=%d err=%v", chunks, err)
	}
	check("apricot quince", "document", 160, 3)
}

func TestDocumentSearchLongTitles(t *testing.T) {
	useProductionAggregateLookups(t)
	enableLocalStoreShadowTest(t)
	cfg := metadataPrepareDatabase(t)
	f := seedReferenceRows(t, 0, 0, 2, referenceSeedOptions{config: &cfg,
		afterProjects: func(d *domain.Bootstrap) {
			at := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
			// The common prefix exceeds MySQL's default sort key length.
			// Put the last visible title at the end of the first 64 keys.
			prefix := strings.Repeat("x", 1100)
			d.Documents = make([]domain.Document, 192)
			for i := 1; i <= len(d.Documents); i++ {
				id := fmt.Sprintf("d%03d", i)
				suffix := "b"
				if i < 64 {
					suffix = "a"
				} else if i == 64 {
					suffix = "z"
				}
				d.Documents[i-1] = domain.Document{
					ID: id, SlugID: id, Title: prefix + suffix, Creator: d.Viewer, Restricted: i > 39 && i != 64,
					Version: 1, CreatedAt: at, UpdatedAt: at,
				}
			}
		},
	})
	f.resources.users, f.resources.workspaces = nil, nil
	for _, name := range []string{"free", "taken"} {
		t.Run(name, func(t *testing.T) {
			if name == "taken" {
				// Leave room for the request, below the optional 4 MiB reservation.
				release, err := f.repository.HoldMetadataReadWorkForTesting(f.repository.MetadataWorkReadRoomForTesting() - (3 << 20))
				personalCheck(t, err)
				defer release()
			}
			r := f.request(t, http.MethodGet, "/api/search/semantic?q=x&sort=title&includeArchived=false&limit=40&types=document", nil)
			room := -1
			ctx := store.WithSQLStatementObserver(r.Context(), func(sql string) {
				if room < 0 && strings.Contains(sql, "metadata_catalog) matching_records") {
					room = f.repository.MetadataWorkReadRoomForTesting()
				}
			})
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
			if w.Code != http.StatusOK {
				t.Fatalf("search status %d", w.Code)
			}
			var page documentBatchPage
			personalCheck(t, json.Unmarshal(w.Body.Bytes(), &page))
			if page.Total != 40 || len(page.Results) != 40 || page.HasMore || page.NextCursor != "" {
				t.Fatalf("total=%d results=%d hasMore=%t cursor=%q", page.Total, len(page.Results), page.HasMore, page.NextCursor)
			}
			for i, result := range page.Results {
				want := fmt.Sprintf("d%03d", i+1)
				if i == 39 {
					want = "d064"
				}
				if result.ID != want {
					t.Fatalf("result %d=%s want %s", i, result.ID, want)
				}
			}
			if room < 0 || (room >= 4<<20) != (name == "free") {
				t.Fatalf("read room at first catalog page=%d", room)
			}
		})
	}
}

// Keep the real result and transaction. Only the first key pair is made
// too large, so the next row is fetched during the drain.
type documentKeyDrain struct {
	driver.Rows
	scan   bool
	cancel context.CancelFunc
	late   error
	count  int
}

func (r *documentKeyDrain) Next(dest []driver.Value) error {
	if err := r.Rows.Next(dest); err != nil {
		return err
	}
	r.count++
	switch r.count {
	case 1:
		if r.scan {
			dest[0] = nil
		} else {
			dest[1] = strings.Repeat("x", 4<<20)
		}
	case 2:
		if r.cancel != nil {
			r.cancel()
		}
	}
	return nil
}

func (r *documentKeyDrain) Close() error {
	if err := r.Rows.Close(); err != nil {
		return err
	}
	return r.late
}

func TestDocumentSearchKeyDrain(t *testing.T) {
	useProductionAggregateLookups(t)
	enableLocalStoreShadowTest(t)
	cfg := metadataPrepareDatabase(t)
	f := seedReferenceRows(t, 0, 0, 2, referenceSeedOptions{config: &cfg,
		beforeServe: func(repo *store.SQLiteStore) { candidatePools(repo, cfg.Driver) },
		afterProjects: func(d *domain.Bootstrap) {
			at := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
			for i := range 80 {
				id := fmt.Sprintf("drain-%03d", i)
				d.Documents = append(d.Documents, domain.Document{ID: id, SlugID: id, Title: "Pear garden", Content: "fruit", Creator: d.Viewer, Version: 1, CreatedAt: at, UpdatedAt: at, Restricted: i < 64})
			}
		},
	})
	f.resources.users, f.resources.workspaces = nil, nil
	repo, ws := f.repository, f.data.Workspace.URLKey
	policy, access, err := repo.IssueQueryAccess(t.Context(), ws, f.viewer.ID)
	personalCheck(t, err)
	redis := miniredis.RunT(t)
	cache, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Prefix: "shared-cache", Addrs: []string{redis.Addr()}, Cache: coordination.SharedCacheConfig{OpTimeout: time.Second}})
	personalCheck(t, err)
	defer cache.Close()
	repo.SetWorkspaceCoordinator(cache)
	defer repo.SetWorkspaceCoordinator(nil)
	q := store.SearchMetadataQuery{Scope: store.IssueRecordQuery{Workspace: ws, Access: &access, Sort: "updatedAt"}, Terms: []string{"pear", "garden"}, Types: map[string]bool{"document": true}, Limit: 4}
	const room = 4 << 20
	free, err := repo.HoldMetadataReadWorkForTesting(repo.MetadataWorkReadRoomForTesting() - room)
	personalCheck(t, err)
	defer free()
	late := errors.New("ordered key close error")
	for _, name := range []string{"late close", "scan and late close", "cancel during drain", "clean fallback"} {
		t.Run(name, func(t *testing.T) {
			evictSharedCache(redis)
			// Admit this request to the shared tier before the fault.
			for range 2 {
				cache.SharedCacheSearchReusable(ws, policy.Viewer.ID, "", q.Terms)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			drain := &documentKeyDrain{}
			switch name {
			case "late close":
				drain.late = late
			case "scan and late close":
				drain.scan, drain.late = true, late
			case "cancel during drain":
				drain.cancel = cancel
			}
			trace := &candidateTrace{orderedKeys: func(rows driver.Rows) driver.Rows {
				drain.Rows = rows
				return drain
			}}
			ctx = context.WithValue(ctx, candidateTraceKey{}, trace)
			pages := 0
			ctx = store.WithSQLStatementObserver(ctx, func(sql string) {
				if !strings.Contains(sql, "metadata_catalog) matching_records") {
					return
				}
				pages++
				want := 0
				if pages > 2 {
					want = room
				}
				if got := repo.MetadataWorkReadRoomForTesting(); got != want {
					t.Errorf("page %d room=%d want=%d", pages, got, want)
				}
			})
			got, err := repo.SearchMetadata(ctx, policy, q)
			if drain.count < 2 || repo.MetadataWorkReadRoomForTesting() != room {
				t.Fatalf("drained rows=%d room=%d err=%v", drain.count, repo.MetadataWorkReadRoomForTesting(), err)
			}
			entries := len(sharedCacheValues(t, redis, "search-meta"))
			if name == "clean fallback" {
				if err != nil || pages != 3 || entries != 1 || len(got.Documents) != 4 || got.Documents[0].ID != "drain-064" {
					t.Fatalf("fallback pages=%d cached=%d documents=%d err=%v", pages, entries, len(got.Documents), err)
				}
				return
			}
			if pages != 2 || entries != 0 {
				t.Errorf("failed drain pages=%d cached=%d", pages, entries)
			}
			if drain.cancel != nil {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel: %v", err)
				}
			} else if !errors.Is(err, late) || errors.Is(err, store.ErrMetadataWorkBudget) || drain.scan && !strings.Contains(strings.SplitN(err.Error(), "\n", 2)[0], "Scan error") {
				t.Fatalf("drain error: %v", err)
			}
		})
	}
}
