package main

import (
	"net/http"
	"net/url"
	"regexp"
	"unicode"
)

type pathGuard struct {
	next   http.Handler
	policy *securityHeaderPolicy
}

func (g pathGuard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if validRequestPath(r) {
		g.next.ServeHTTP(w, r)
		return
	}
	if g.policy != nil {
		g.policy.apply(w.Header(), r)
	}
	id := newRequestID()
	w.Header().Set("X-Request-ID", id)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusBadRequest, apiErrorBody{Error: "Invalid request path", Code: "invalid_path", Type: apiErrorInvalidInput, RequestID: id})
}

func validRequestPath(r *http.Request) bool {
	// With no RawPath, Path is exactly the first decoding of EscapedPath.
	path := r.URL.Path
	if r.URL.RawPath != "" {
		path, _ = url.PathUnescape(r.URL.EscapedPath())
	}
	for depth := 1; ; depth++ {
		start, punctuation, encoded := 0, false, false
		for i, c := range path {
			switch {
			case c == '/':
				if path[start:i] == "." || path[start:i] == ".." {
					return false
				}
				start = i + 1
			case c == '\\' || unicode.IsControl(c):
				return false
			case c == ';' || c == '\'' || c == '"':
				punctuation = true
			case c == '%' && directiveEscapeAt(path, i):
				encoded = true
			}
		}
		if !encoded || depth == 5 {
			return depth == 1 && path[start:] != "." && path[start:] != ".." && (!punctuation || storedPathValue(r))
		}
		var err error
		path, err = url.PathUnescape(path)
		if err != nil {
			return false
		}
	}
}

// Match quotes and semicolons only within one escaped segment holding a stored value.
const pathSlug = `(?:[a-zA-Z0-9-]|%[89A-Fa-f][0-9A-Fa-f])+`

var filePathName = regexp.MustCompile(`^/(uploads|api/files/signed)/(((agent|customer_request|document|initiative_comment|loop|project_comment|update)_)?attachment|mcp)_[^/]+$`)
var resourcePath = regexp.MustCompile(`^/(scim/v2/` + pathSlug + `/(Users|Groups)/[^/]+|` +
	`api/teams/[^/]+(/settings|/members(/[a-zA-Z0-9_-]+)?)?|` +
	`api/issue-records/[^/]+-[0-9]+(/context|/history|/related|/similar|/suggestions)?|api/issues/[^/]+-[0-9]+/suggestions|` +
	`api/application-policies/[^/]+(/authorization|/oauth/start|/headers|/connect)?|internal/coding-runtime/mcp/[^/]+)$`)
var pagePath = regexp.MustCompile(`^/` + pathSlug + `/((issue|project|initiative)-label/[^/]+|` +
	`(team|settings/teams)/[^/]+(/[a-zA-Z0-9_-]+)*|issue/[^/]+-[0-9]+(/` + pathSlug + `)?)$`)

func storedPathValue(r *http.Request) bool {
	p := r.URL.EscapedPath()
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if serverRoute(r.URL.Path) {
		return resourcePath.MatchString(p) || read && filePathName.MatchString(r.URL.Path) && filePathName.MatchString(p)
	}
	return read && pagePath.MatchString(p)
}
