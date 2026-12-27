package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestDocumentListConnectionFilters(t *testing.T) {
	p := newSyncChangesPair(t)
	workspace, public := p.data.Workspace.URLKey, p.data.Teams[0].ID
	guest, reader := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("reader-")+"@example.test", "guest", public)
	author := p.data.Viewer
	ctx := store.ContextWithActor(workspaceFixtureContext(t.Context()), author)
	if err := p.repository.MutateWorkspace(ctx, workspace, "test.document_filters", "", nil, func(data *domain.Bootstrap) error {
		data.Documents = nil
		for i, id := range []string{"0", "1", "2", "3", "4", "5", "6", "7", "8"} {
			at := time.Date(2025, 5, 1, i, 0, 0, 0, time.UTC)
			doc := domain.Document{ID: id, Title: "May Orchard notes", Icon: "leaf", Creator: author, TeamIDs: []string{public}, CreatedAt: at, UpdatedAt: at}
			switch id {
			case "1":
				doc.Title, doc.Content = "Delivery", "Orchard"
			case "3":
				doc.Icon = "Leaf"
			case "5":
				doc.Creator = reader
			case "7":
				doc.Title, doc.Icon, doc.Creator = "Delivery", "box", reader
			case "8":
				doc.TeamIDs = []string{p.private}
			}
			data.Documents = append(data.Documents, doc)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peer := holdBrowserPeer(t, p)
	read := func(t *testing.T, query string) *httptest.ResponseRecorder {
		t.Helper()
		path := "/api/documents?" + query
		installed := browserPeerGET(t, p, p.host.Config.Handler, guest, path)
		waiting := browserPeerGET(t, p, peer, guest, path)
		if installed.Code != waiting.Code || !reflect.DeepEqual(decodeRecorder[any](t, installed, installed.Code), decodeRecorder[any](t, waiting, waiting.Code)) {
			t.Fatalf("installed and waiting responses differ for %s (%d, %d)", query, installed.Code, waiting.Code)
		}
		return installed
	}
	ids := func(docs []domain.Document) []string {
		var result []string
		for _, doc := range docs {
			result = append(result, doc.ID)
		}
		return result
	}
	creator := "creatorId=" + url.QueryEscape(author.ID)
	all := creator + "&icon=leaf&q=orchard"
	for _, tc := range []struct {
		name, query string
		want        []string
	}{
		{"creator", creator, []string{"6", "4", "3", "2", "1", "0"}},
		{"icon", "icon=leaf", []string{"6", "5", "4", "2", "1", "0"}},
		{"title", "q=+oRCHard+", []string{"6", "5", "4", "3", "2", "0"}},
		{"combined", all, []string{"6", "4", "2", "0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cursor := ""
			for i := 0; i < len(tc.want); i += 2 {
				page := decodeRecorder[connection[domain.Document]](t, read(t, "connection=1&limit=2&"+tc.query+cursor), http.StatusOK)
				info := page.PageInfo
				if got := ids(page.Nodes); !slices.Equal(got, tc.want[i:i+2]) || info.HasPreviousPage != (i > 0) || info.HasNextPage != (i+2 < len(tc.want)) || info.EndCursor == nil || info.StartCursor == nil {
					t.Fatalf("offset %d: IDs %v, page info %+v, want %v total %d", i, got, info, tc.want[i:i+2], len(tc.want))
				}
				if i == 2 {
					back := decodeRecorder[connection[domain.Document]](t, read(t, "last=2&"+tc.query+"&before="+url.QueryEscape(*info.StartCursor)), http.StatusOK)
					if !slices.Equal(ids(back.Nodes), tc.want[:2]) || back.PageInfo.HasPreviousPage || !back.PageInfo.HasNextPage {
						t.Fatal("incorrect previous page")
					}
				}
				cursor = "&cursor=" + url.QueryEscape(*info.EndCursor)
			}
		})
	}
	t.Run("foreignCursor", func(t *testing.T) {
		page := decodeRecorder[connection[domain.Document]](t, read(t, "first=1&"+all), http.StatusOK)
		if page.PageInfo.EndCursor == nil {
			t.Fatal("missing cursor")
		}
		for _, other := range []string{
			"icon=leaf&q=orchard", creator + "&q=orchard", creator + "&icon=leaf", "",
			all + "&teamId=" + url.QueryEscape(public), all + "&includeArchived=true",
			all + "&query=orchard", all + "&filter=" + url.QueryEscape(`{"title":{"contains":"notes"}}`),
		} {
			for _, direction := range []string{"first=1&after=", "last=1&before="} {
				if w := read(t, direction+url.QueryEscape(*page.PageInfo.EndCursor)+"&"+other); w.Code != http.StatusBadRequest {
					t.Errorf("cursor with %q returned %d", other, w.Code)
				}
			}
		}
		plain := decodeRecorder[connection[domain.Document]](t, read(t, "first=1"), http.StatusOK)
		if plain.PageInfo.EndCursor == nil || read(t, "first=1&"+all+"&after="+url.QueryEscape(*plain.PageInfo.EndCursor)).Code != http.StatusBadRequest {
			t.Fatal("expected an unfiltered cursor to be refused on a filtered page")
		}
		team := "first=1&teamId=" + url.QueryEscape(public) + "&after="
		if w := read(t, team+url.QueryEscape(*plain.PageInfo.EndCursor)); w.Code != http.StatusBadRequest {
			t.Fatalf("unfiltered cursor with a team returned %d", w.Code)
		}
		// A cursor from an older server has no filter key: it still pages with the filters that server knew.
		legacy, err := decodePageCursor(*plain.PageInfo.EndCursor, "createdAt")
		if err != nil {
			t.Fatal(err)
		}
		legacy.FilterKey = ""
		raw, _ := json.Marshal(legacy)
		if w := read(t, team+base64.RawURLEncoding.EncodeToString(raw)); w.Code != http.StatusOK {
			t.Fatalf("cursor without a filter key returned %d", w.Code)
		}
	})
	t.Run("array", func(t *testing.T) {
		docs := decodeRecorder[[]domain.Document](t, read(t, all), http.StatusOK)
		if got := ids(docs); !slices.Equal(got, []string{"6", "4", "2", "1", "0"}) {
			t.Fatalf("array filters with title and content search returned %v", got)
		}
	})
	p.assertBehind(t)
}
