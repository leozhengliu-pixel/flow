package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A registered write needs both halves of its contract, and only the credentials
// whose live state grantWrite can recheck may skip the installed wait.
func TestRouteWriteModes(t *testing.T) {
	for pattern, rule := range routeWriteModes {
		// Mixed routes retain their COLD scope for the installed fallback.
		// Only the issue-specific request can enter the SQL writer.
		want := "hot"
		switch pattern {
		case "DELETE /api/issue-records/{id}/relations/{relationId}":
			want = "cold: server/server.deleteRelation"
		case "PUT /api/subscriptions/{type}/{id}":
			want = "cold: server/server.addSubscription"
		case "DELETE /api/subscriptions/{type}/{id}":
			want = "cold: server/server.removeSubscription"
		case "POST /api/trash/{id}/restore":
			want = "cold: server/server.restoreTrashEntry"
		}
		if method, _, _ := strings.Cut(pattern, " "); method == http.MethodGet || scaleRouteTemperature[pattern] != want {
			t.Errorf("unexpected write registration %s", pattern)
		}
		if rule.target == nil || rule.grant == nil {
			t.Errorf("%s has no complete admission", pattern)
		}
	}
	repo, err := store.OpenDatabaseContext(t.Context(), platformDatabaseFixtureScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	const pattern = "POST /api/route-write-mode-test/{id}"
	rule := &routeWriteRule{keys: true, target: func(_ *server, r *http.Request) string { return "one" }}
	routeWriteModes[pattern] = rule
	defer delete(routeWriteModes, pattern)
	mux := http.NewServeMux()
	mux.Handle(pattern, http.NotFoundHandler())
	user := domain.User{ID: "u", Active: true}
	app := domain.User{ID: "app_one", Active: true, App: true}
	key := &domain.APIKey{ID: "key", TeamRestriction: "selected", TeamIDs: []string{"team"}}
	bot := &domain.APIKey{ID: "key", Actor: "app"}
	for _, test := range []struct {
		name string
		user domain.User
		key  *domain.APIKey
		keys bool
		want bool
	}{
		{"session", user, nil, false, true},
		{"key", user, key, true, true},
		{"key without opt in", user, key, false, false},
		{"application key", user, bot, true, false},
		{"application user", app, key, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			rule.keys = test.keys
			credential := authenticatedCredential{userID: test.user.ID, apiKey: test.key}
			ctx := context.WithValue(t.Context(), coldAuthorizationMuxKey{}, mux)
			ctx = context.WithValue(ctx, authUserContextKey{}, test.user)
			r := httptest.NewRequest(http.MethodPost, "/api/route-write-mode-test/x", nil)
			if test.key == nil {
				credential.sessionToken = "token"
				r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "token"})
			} else {
				r.Header.Set("Authorization", "Bearer test")
				ctx = context.WithValue(ctx, apiKeyContextKey{}, *test.key)
			}
			r = r.WithContext(context.WithValue(ctx, authenticatedCredentialKey{}, credential))
			svc := &server{store: repo, coordinator: &coordination.Redis{}}
			admitted := &writeAdmission{rule: svc.routeWriteRule(r)}
			if admitted.rule != rule || admitted.bindCredential(r) != test.want {
				t.Fatalf("admission does not match %t", test.want)
			}
		})
	}
}
