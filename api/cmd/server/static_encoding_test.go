package main

import (
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	appconfig "flow/api/internal/config"
)

func TestStaticAssetEncodings(t *testing.T) {
	dir := webBuild(t, "app.js", "app.js", "app.js.br", "app.js.gz", "theme.css", "theme.css.br", "photo.png", "photo.png.br", "orphan.js.br", "old.js", "link.js")
	previous := webBuild(t, "prior.js", "prior.js", "prior.js.br", "legacy.js")
	body := func(name string) string {
		content := "/* " + name + " */ export default 1"
		if strings.HasSuffix(name, ".br") || strings.HasSuffix(name, ".gz") {
			return content
		}
		return strings.Repeat(content, 60)
	}
	for root, names := range map[string][]string{dir: {"app.js", "theme.css", "photo.png", "old.js", "link.js"}, previous: {"prior.js", "legacy.js"}} {
		for _, name := range names {
			if err := os.WriteFile(filepath.Join(root, "assets", name), []byte(body(name)), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, name := range []string{"index.html.br", "outside.js", "outside.js.br"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"link.js.br", "escape.js"} {
		if err := os.Symlink(filepath.Join(dir, "outside.js"), filepath.Join(dir, "assets", name)); err != nil {
			t.Fatal(err)
		}
	}
	s := &server{staticPath: dir, assets: newAssetFallback(appconfig.AssetsConfig{PreviousPath: carried(t, previous)})}
	handler := s.withStaticFiles(http.NotFoundHandler())
	request := func(method, path, accept, match, span string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		for key, value := range map[string]string{"Accept-Encoding": accept, "If-None-Match": match, "Range": span} {
			if value != "" {
				r.Header.Set(key, value)
			}
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	for _, tc := range []struct{ accept, encoding, suffix string }{
		{"", "", ""}, {"identity", "", ""}, {"br, gzip", "br", ".br"}, {"gzip, br", "br", ".br"},
		{"gzip;q=1, BR;q=0.2", "gzip", ".gz"}, {"gzip;q=0, *;q=0.5", "br", ".br"},
		{"br;q=0, *", "gzip", ".gz"}, {"*", "br", ".br"}, {"identity;q=1, gzip;q=0.3, br;q=0.6", "", ""},
		{"*;q=0, identity", "", ""}, {"identity;q=0, br;q=0.1", "br", ".br"}, {"br;q=0,gzip;q=0", "", ""},
		{"br;q=invalid,gzip", "gzip", ".gz"}, {"br;q=NaN", "", ""},
	} {
		t.Run(tc.accept, func(t *testing.T) {
			for _, method := range []string{"GET", "HEAD"} {
				w := request(method, "/assets/app.js", tc.accept, "", "")
				h := w.Header()
				want := body("app.js" + tc.suffix)
				if w.Code != 200 || h.Get("Content-Encoding") != tc.encoding || h.Get("Content-Type") != mime.TypeByExtension(".js") || h.Get("Content-Length") != strconv.Itoa(len(want)) || h.Get("Vary") != "Accept-Encoding" || h.Get("Cache-Control") != assetImmutableCache {
					t.Fatalf("%s: %d %v", method, w.Code, h)
				}
				if method == "HEAD" {
					want = ""
				}
				if w.Body.String() != want {
					t.Fatalf("%s body %q", method, w.Body.String())
				}
			}
		})
	}
	for _, encoding := range []string{"identity", "br", "gzip"} {
		tag := request("GET", "/assets/app.js", encoding, "", "").Header().Get("ETag")
		if tag == "" {
			t.Fatalf("no tag for %s", encoding)
		}
		for _, method := range []string{"GET", "HEAD"} {
			for _, other := range []string{"identity", "br", "gzip"} {
				w := request(method, "/assets/app.js", other, tag, "")
				if encoding == other {
					if w.Code != 304 || w.Body.Len() != 0 || w.Header().Get("ETag") != tag || w.Header().Get("Vary") != "Accept-Encoding" {
						t.Fatalf("%s revalidation: %d %v", encoding, w.Code, w.Header())
					}
				} else if w.Code != 200 {
					t.Fatalf("tag for %s matched %s", encoding, other)
				}
			}
		}
	}
	w := request("GET", "/assets/app.js", "br,gzip", "", "bytes=2-5")
	if w.Code != 206 || w.Body.String() != body("app.js")[2:6] || w.Header().Get("Content-Encoding") != "" || w.Header().Get("Content-Length") != "4" {
		t.Fatalf("range: %d %v %q", w.Code, w.Header(), w.Body.String())
	}
	for _, tc := range []struct {
		path, accept   string
		status         int
		encoding, want string
	}{
		{"/assets/theme.css", "br", 200, "br", body("theme.css.br")},
		{"/assets/photo.png", "br,gzip", 200, "", body("photo.png")},
		{"/assets/link.js", "br", 200, "", body("link.js")},
		{"/assets/old.js", "br", 200, "", body("old.js")},
		{"/assets/prior.js", "br", 200, "br", body("prior.js.br")},
		{"/assets/old.js", "gzip,br", 200, "gzip", body("old.js")},
		{"/assets/old.js", "gzip,identity;q=0", 200, "gzip", body("old.js")},
		{"/assets/theme.css", "gzip", 200, "gzip", body("theme.css")},
		{"/assets/legacy.js", "gzip,br", 200, "gzip", body("legacy.js")},
		{"/outside.js", "br", 200, "", "outside.js"},
		{"/assets/app.js", "*;q=0", 406, "", ""},
		{"/assets/old.js", "br,identity;q=0", 406, "", ""},
		{"/assets/photo.png", "br,identity;q=0", 406, "", ""},
	} {
		w := request("GET", tc.path, tc.accept, "", "")
		if w.Code != tc.status || w.Header().Get("Content-Encoding") != tc.encoding {
			t.Fatalf("%s: %d %v", tc.path, w.Code, w.Header())
		}
		if tc.status != 200 {
			continue
		}
		if w.Header().Get("Content-Type") != mime.TypeByExtension(filepath.Ext(tc.path)) {
			t.Fatalf("%s type %v", tc.path, w.Header())
		}
		got := w.Body.String()
		if tc.encoding == "gzip" {
			z, err := gzip.NewReader(w.Body)
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(z)
			z.Close()
			if err != nil {
				t.Fatal(err)
			}
			got = string(data)
		}
		if got != tc.want {
			t.Fatalf("%s: %q", tc.path, got)
		}
	}
	for _, path := range []string{"/assets/app.js.br", "/assets/app.js.gz", "/assets/prior.js.br", "/assets/orphan.js", "/assets/escape.js", "/assets/../outside.js", "/assets/../index.html", "/assets/%2e%2e/outside.js", "/assets/sub/../app.js", "/x/../assets/app.js.br"} {
		if w := request("GET", path, "br", "", ""); w.Code != 404 || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %v", path, w.Code, w.Header())
		}
	}
	if w := request("GET", "/", "br", "", ""); w.Code != 200 || !strings.HasPrefix(w.Body.String(), "<!doctype html>") || w.Header().Get("Content-Encoding") != "" {
		t.Errorf("page: %d %v", w.Code, w.Header())
	}
}

func TestStaticAssetPreconditions(t *testing.T) {
	dir := webBuild(t, "app.js", "app.js", "app.js.br", "app.js.gz", "legacy.js")
	for _, name := range []string{"app.js", "legacy.js"} {
		if err := os.WriteFile(filepath.Join(dir, "assets", name), []byte(strings.Repeat("abcd", 512)), 0644); err != nil {
			t.Fatal(err)
		}
	}
	handler := (&server{staticPath: dir}).withStaticFiles(http.NotFoundHandler())
	for _, name := range []string{"app.js", "legacy.js"} {
		for _, coding := range []string{"br", "gzip", "identity"} {
			request := func(method, header, value string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, "/assets/"+name, nil)
				r.Header.Set("Accept-Encoding", coding)
				if header != "" {
					r.Header.Set(header, value)
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Header().Get("Vary") != "Accept-Encoding" {
					t.Fatal("missing Vary", name, coding)
				}
				return w
			}
			tag := request("GET", "", "").Header().Get("ETag")
			if tag == "" {
				t.Fatal("missing tag")
			}
			for _, method := range []string{"GET", "HEAD"} {
				for _, tc := range []struct {
					header, value string
					status        int
				}{{"If-Match", `"old"`, 412}, {"If-None-Match", tag, 304}} {
					w := request(method, tc.header, tc.value)
					if w.Code != tc.status || w.Body.Len() != 0 || w.Header().Get("Content-Length") != "" || w.Header().Get("Content-Encoding") != "" {
						t.Errorf("%s %s %s %s: %d %v body=%d", method, name, coding, tc.header, w.Code, w.Header(), w.Body.Len())
					}
				}
			}
			w := request("GET", "Range", "bytes=1-2")
			if w.Code != 206 || w.Body.String() != "bc" || w.Header().Get("Content-Encoding") != "" || w.Header().Get("Content-Length") != "2" {
				t.Fatal(name, coding, w.Code, w.Header())
			}
		}
	}
}

func TestStaticAssetHeadRepresentations(t *testing.T) {
	dir := webBuild(t, "app.js", "app.js", "app.js.br", "app.js.gz", "legacy.js")
	for _, name := range []string{"app.js", "legacy.js"} {
		if err := os.WriteFile(filepath.Join(dir, "assets", name), []byte(strings.Repeat("abcd", 512)), 0644); err != nil {
			t.Fatal(err)
		}
	}
	handler := (&server{staticPath: dir}).withStaticFiles(http.NotFoundHandler())
	for _, name := range []string{"app.js", "legacy.js"} {
		for _, coding := range []string{"br", "gzip", "identity"} {
			request := func(method, span string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, "/assets/"+name, nil)
				r.Header.Set("Accept-Encoding", coding)
				if span != "" {
					r.Header.Set("Range", span)
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				return w
			}
			get := request("GET", "")
			for _, span := range []string{"", "bytes=1-2"} {
				w := request("HEAD", span)
				if w.Code != 200 || w.Body.Len() != 0 || get.Body.Len() == 0 {
					t.Errorf("%s %s range=%q: %d body=%d", name, coding, span, w.Code, w.Body.Len())
				}
				for _, key := range []string{"Content-Length", "Content-Encoding", "ETag", "Vary", "Content-Range"} {
					if w.Header().Get(key) != get.Header().Get(key) {
						t.Errorf("%s %s %s: HEAD %q GET %q", name, coding, key, w.Header().Get(key), get.Header().Get(key))
					}
				}
			}
		}
	}
}
