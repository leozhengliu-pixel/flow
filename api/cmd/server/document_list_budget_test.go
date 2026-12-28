package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestDocumentListWithoutIndex(t *testing.T) {
	const count = 320
	const path = "/api/documents?first=20&orderBy=updatedAt"
	const private = "private-filing-team"
	id := func(i int) string { return fmt.Sprintf("notes-%03d", i) }
	f := seedReferenceRows(t, 0, 0, 2, referenceSeedOptions{afterProjects: func(d *domain.Bootstrap) {
		d.Teams = append(d.Teams, domain.Team{ID: private, Name: "Private", Key: "PRV", Private: true})
		d.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		d.Documents = nil
		for i := range count {
			doc := domain.Document{ID: id(i), SlugID: id(i), Title: "Notes", Creator: d.Viewer, TeamIDs: []string{d.Teams[0].ID}, CreatedAt: at, UpdatedAt: at, Version: 1}
			if i < 31 {
				doc.Content = "orchard"
			}
			if i == 31 {
				doc.Content = "solstice"
			}
			doc.Permissions = defaultDocumentGrants(doc, at)
			d.Documents = append(d.Documents, doc)
		}
		// Both would sort ahead of the tied public documents.
		for _, doc := range []domain.Document{
			{ID: "restricted", Restricted: true, TeamIDs: []string{d.Teams[0].ID}},
			{ID: "private-team-notes", TeamIDs: []string{private}},
		} {
			doc.Title, doc.Content, doc.Creator = "Notes", "orchard", d.Viewer
			doc.CreatedAt, doc.UpdatedAt = at, at.Add(time.Hour)
			d.Documents = append(d.Documents, doc)
		}
	}})
	repo := f.repository
	defer repo.SetMetadataWorkLimitForTesting(12 << 20)()
	start := repo.MetadataWorkUsedForTesting()
	get := func(t *testing.T, ctx context.Context, route string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, f.request(t, http.MethodGet, route, nil).WithContext(ctx))
		if held := repo.MetadataWorkUsedForTesting(); held != start {
			t.Errorf("%s left %d bytes of work", route, held-start)
		}
		if bytes.Contains(w.Body.Bytes(), []byte(private)) {
			t.Error("private team in document response")
		}
		return w
	}
	type page = connection[struct{ ID string }]
	list := func(t *testing.T, indexed bool) []page {
		t.Helper()
		var pages []page
		for _, tc := range []struct {
			word       string
			last, hits int
		}{{"", count - 1, count}, {"solstice", 31, 1}, {"orchard", 30, 31}} {
			route := path
			if tc.word != "" {
				route += "&query=" + tc.word
			}
			for offset := 0; offset <= 20; offset += 20 {
				builds, reads := store.ResourcePolicyIndexStats()
				var attempts, refusals, nodes int
				stop := repo.ObserveMetadataWorkForTesting(func(_, size int, denied bool) {
					// Each attempt opens one installed source. Access checks
					// can reserve the same amount as the directory's base.
					if size == 64<<10+len(f.data.Workspace.URLKey)*8 && calledFrom(".beginResourceDirectoryRead") && calledFrom(".BeginInstalledMetadataRead") {
						attempts++
					}
					if size == 512 {
						nodes++
					}
					if denied {
						refusals++
					}
				})
				w := get(t, t.Context(), route)
				stop()
				p := decodeRecorder[page](t, w, http.StatusOK)
				after, served := store.ResourcePolicyIndexStats()
				if attempts != 1 || refusals != 0 {
					t.Fatalf("%s: attempts=%d refusals=%d", route, attempts, refusals)
				}
				// Other collections can also use indexes. Only a direct
				// document scan charges a node for every document.
				if (served > reads) != indexed || !indexed && after != builds || (nodes < count) != indexed {
					t.Fatalf("%s: builds=%d reads=%d nodes=%d", route, after-builds, served-reads, nodes)
				}
				want := min(20, max(0, tc.hits-offset))
				info := p.PageInfo
				if len(p.Nodes) != want || info.HasNextPage != (offset+want < tc.hits) || want > 0 && info.EndCursor == nil {
					t.Fatalf("%s: %d documents, page info %+v", route, len(p.Nodes), info)
				}
				for i, node := range p.Nodes {
					if node.ID != id(tc.last-offset-i) {
						t.Fatalf("%s: unexpected document %s at %d", route, node.ID, i)
					}
				}
				pages = append(pages, p)
				if offset == 0 {
					route += "&after=" + url.QueryEscape(*info.EndCursor)
				}
			}
		}
		return pages
	}

	var direct []page
	func() {
		defer store.FillDirectoryIndexForTesting(t)()
		direct = list(t, false)

		// Interrupt the direct scan after it has retained many policy nodes.
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var nodes, middle int
		stop := repo.ObserveMetadataWorkForTesting(func(held, size int, denied bool) {
			if size == 512 && !denied && calledFrom(".policy") {
				nodes++
				if nodes == count/2 {
					middle = held
					cancel()
				}
			}
		})
		w := get(t, ctx, path)
		stop()
		if middle == 0 || ctx.Err() != context.Canceled || bytes.Contains(w.Body.Bytes(), []byte(`"nodes"`)) {
			t.Fatal("expected cancellation during policy projection without a partial page")
		}
		defer repo.SetMetadataWorkLimitForTesting(middle)()
		var refused bool
		stop = repo.ObserveMetadataWorkForTesting(func(_, _ int, denied bool) {
			if denied && calledFrom(".policy") {
				refused = true
			}
		})
		w = get(t, t.Context(), path)
		stop()
		if !refused || w.Code != http.StatusServiceUnavailable || bytes.Contains(w.Body.Bytes(), []byte(`"nodes"`)) {
			t.Fatalf("policy refusal=%t HTTP %d, want 503 without a page", refused, w.Code)
		}
	}()
	if !reflect.DeepEqual(direct, list(t, true)) {
		t.Fatal("ordered document IDs or page cursors differ with the index")
	}
}
