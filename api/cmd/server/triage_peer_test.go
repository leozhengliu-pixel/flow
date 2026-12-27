package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func pollTriageSuggestions(t *testing.T, peer *server, f scalePlatformFixture, client *http.Client, ctx context.Context, wantCalls int, change func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	calls := 0
	mux.HandleFunc("GET /api/issue-records/{id}/suggestions", func(w http.ResponseWriter, r *http.Request) {
		calls++
		if change != nil {
			change(r)
		}
		peer.listIssueSuggestions(w, r)
	})
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/issue-records/scope-child/suggestions", nil)
	r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
	for _, cookie := range client.Jar.Cookies(r.URL) {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, r)
	if calls != wantCalls {
		t.Fatalf("poll dispatched %d times, status %d, Retry-After %q", calls, w.Code, w.Header().Get("Retry-After"))
	}
	return w
}

func TestTriageSuggestionsBrowserDelivery(t *testing.T) {
	writer := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := apiKeyScopeFixture(t, writer)
	workspace := f.data.Workspace.URLKey
	client, _ := resourceAccessScaleJoin(t, f, "Reader", idgen.New("reader-")+"@example.test", "member", "scope-public")
	setPolicy := func(t *testing.T, requireFactor bool) {
		t.Helper()
		if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.triage_policy", "", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
			data.WorkspaceSettings.RequireTwoFactor = requireFactor
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	setPolicy(t, false)
	poll := func(t *testing.T, ctx context.Context, change func()) *httptest.ResponseRecorder {
		t.Helper()
		return pollTriageSuggestions(t, f.service, f, client, ctx, 1, func(r *http.Request) {
			if r.Context().Value(issueReadSnapshotKey{}) != nil || r.Context().Value(triagePointReadKey{}) == nil {
				t.Fatal("expected an installed browser poll")
			}
			change()
		})
	}
	t.Run("session duration", func(t *testing.T) {
		now := time.Now()
		ctx := store.WithSessionDurationClockForTesting(t.Context(), func() time.Time { return now })
		got := poll(t, ctx, func() { now = now.AddDate(10, 0, 0) })
		if got.Code != http.StatusForbidden || strings.Contains(got.Body.String(), "scope-child") {
			t.Fatalf("expired poll=%d %s", got.Code, got.Body)
		}
	})
	t.Run("second factor on reread", func(t *testing.T) {
		got := poll(t, t.Context(), func() {
			f.service.finishTriageRun(triageRunKey(workspace, "scope-child"), time.Time{}, true)
			setPolicy(t, true)
		})
		if got.Code != http.StatusForbidden || !strings.Contains(got.Body.String(), `"mfa_required"`) {
			t.Fatalf("updated sign-in policy: %d %s", got.Code, got.Body)
		}
	})
}

func TestTriageSuggestionsDuringPeerLag(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, writer)
	workspace := f.data.Workspace.URLKey
	client, member := resourceAccessScaleJoin(t, f, "Triage member", idgen.New("triage-")+"@example.test", "member", "scope-public", "scope-private")
	peer := documentDetailPeer(t, config, workspace)
	const path = "/api/issue-records/scope-child/suggestions"
	if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.triage_suggestions", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
		data.IssueSuggestions = append(data.IssueSuggestions,
			domain.IssueSuggestion{ID: "shared-choice", IssueID: "scope-child", State: "active", Type: "label", SuggestedLabelID: "scope-label"},
			domain.IssueSuggestion{ID: "private-choice", IssueID: "scope-child", State: "active", Type: "project", SuggestedProjectID: "scope-hidden-project"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	behind := func() {
		t.Helper()
		if state, err := peer.store.WorkspacePeerState(t.Context(), workspace); err != nil || state.Current {
			t.Fatalf("expected a held installation, current=%t err=%v", state.Current, err)
		}
	}
	behind()
	poll := func(t *testing.T, ctx context.Context, wantCalls int, change func(*http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		return pollTriageSuggestions(t, peer, f, client, ctx, wantCalls, change)
	}
	get := func(change func(*http.Request)) *httptest.ResponseRecorder {
		return poll(t, t.Context(), 1, change)
	}
	compare := func(private bool) {
		t.Helper()
		want := resourceAccessScaleRead(t, f, client, "", http.MethodGet, path, workspace)
		if want.Code != http.StatusOK || !bytes.Contains(want.Body.Bytes(), []byte("shared-choice")) ||
			bytes.Contains(want.Body.Bytes(), []byte("private-choice")) != private {
			t.Fatalf("unexpected current-server suggestions: %d %s", want.Code, want.Body)
		}
		got := get(nil)
		if got.Code != want.Code || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
			t.Fatalf("held poll: %d %s, want %s", got.Code, got.Body, want.Body)
		}
	}
	t.Run("installation starts during freshness check", func(t *testing.T) {
		v := &peer.workspaceVersions
		v.mu.Lock()
		held := v.loading[workspace]
		delete(v.loading, workspace)
		v.mu.Unlock()
		restore := func() {
			v.mu.Lock()
			v.loading[workspace] = held
			v.mu.Unlock()
		}
		defer restore()
		started := false
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if !started && strings.Contains(q, "LEFT JOIN workspace_record_journal_heads j") {
				started = true
				restore()
			}
		})
		got := poll(t, ctx, 1, func(r *http.Request) {
			read, _ := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
			if read == nil || read.detached == nil {
				t.Fatal("expected a detached browser policy")
			}
		})
		if !started || got.Code != http.StatusOK || !bytes.Contains(got.Body.Bytes(), []byte("shared-choice")) {
			t.Fatalf("started=%t poll=%d %s", started, got.Code, got.Body)
		}
	})
	compare(true)
	// Each attempt reads the browser policy, the live point stamp and then
	// the recovery stamp. Count again from dispatch on the one allowed retry.
	for _, tc := range []struct {
		name  string
		stamp int
		twice bool
	}{
		{"another member changes teams before point read", 2, false},
		{"another member changes teams during recovery", 3, false},
		{"recovery shares the single retry", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, other := resourceAccessScaleJoin(t, f, "Other reader", idgen.New("other-")+"@example.test", "member", "scope-public")
			stamps, changes := 0, 0
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.Contains(q, "FROM workspace_states CROSS JOIN record_journal_mode m") {
					stamps++
					if stamps == tc.stamp && (changes == 0 || tc.twice) {
						changes++
						if err := writer.SetTeamMembership(t.Context(), f.data.Workspace.ID, "scope-private", other.ID, "member", changes == 1); err != nil {
							t.Fatal(err)
						}
					}
				}
			})
			retried := false
			got := poll(t, ctx, 2, func(r *http.Request) {
				stamps = 0
				if retry, ok := r.Context().Value(issueReadRetryKey{}).(issueReadRetry); ok {
					retried = retry.workspaceID == f.data.Workspace.ID
				}
			})
			if tc.twice {
				if !retried || changes != 2 || got.Code != http.StatusServiceUnavailable || got.Header().Get("Retry-After") == "" || strings.Contains(got.Body.String(), "choice") {
					t.Fatalf("retried=%t changes=%d poll=%d %s", retried, changes, got.Code, got.Body)
				}
			} else if !retried || changes != 1 || got.Code != http.StatusOK || !bytes.Contains(got.Body.Bytes(), []byte("private-choice")) {
				t.Fatalf("retried=%t changes=%d poll=%d %s", retried, changes, got.Code, got.Body)
			}
		})
	}
	t.Run("reader suspended during recovery", func(t *testing.T) {
		reader, user := resourceAccessScaleJoin(t, f, "Reader", idgen.New("reader-")+"@example.test", "member", "scope-public")
		stamps := 0
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM workspace_states CROSS JOIN record_journal_mode m") {
				stamps++
				if stamps == 3 {
					if err := writer.SuspendMember(t.Context(), f.data.Workspace.ID, user.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
		got := pollTriageSuggestions(t, peer, f, reader, ctx, 0, nil)
		if stamps != 3 || got.Code != http.StatusForbidden || strings.Contains(got.Body.String(), "choice") {
			t.Fatalf("suspended reader: stamps=%d poll=%d %s", stamps, got.Code, got.Body)
		}
	})
	changed := get(func(*http.Request) {
		if err := writer.SetTeamMembership(t.Context(), f.data.Workspace.ID, "scope-private", member.ID, "member", false); err != nil {
			t.Fatal(err)
		}
	})
	if changed.Code != http.StatusServiceUnavailable || changed.Header().Get("Retry-After") == "" || bytes.Contains(changed.Body.Bytes(), []byte("private-choice")) {
		t.Fatalf("expected a retry after team access changed, got %d %s", changed.Code, changed.Body)
	}
	compare(false)
	setEnabled := func(t *testing.T, enabled bool) {
		t.Helper()
		settings := authRequest[domain.WorkspaceSettings](t, f.admin, http.MethodPatch, f.host.URL+"/api/workspace/preferences",
			map[string]any{"featureFlags": map[string]bool{"triage-intelligence": enabled}}, workspace, http.StatusOK)
		if triageIntelligenceEnabled(settings) != enabled {
			t.Fatal("unexpected triage setting on the writer")
		}
	}
	disabled := get(func(*http.Request) { setEnabled(t, false) })
	if disabled.Code != http.StatusForbidden || bytes.Contains(disabled.Body.Bytes(), []byte("shared-choice")) {
		t.Fatalf("triage disabled before delivery: %d %s", disabled.Code, disabled.Body)
	}
	setEnabled(t, true)
	t.Run("feature changes during final credential check", func(t *testing.T) {
		delivering, switched := false, false
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if delivering && !switched && strings.Contains(q, "SELECT s.user_id,s.expires_at,u.active FROM auth_sessions") {
				switched = true
				setEnabled(t, false)
			}
		})
		defer setEnabled(t, true)
		got := poll(t, ctx, 1, func(*http.Request) { delivering = true })
		if !switched || got.Code != http.StatusForbidden || bytes.Contains(got.Body.Bytes(), []byte("shared-choice")) {
			t.Fatalf("switched=%t poll=%d %s", switched, got.Code, got.Body)
		}
	})
	t.Run("session duration at delivery", func(t *testing.T) {
		now := time.Now()
		ctx := store.WithSessionDurationClockForTesting(t.Context(), func() time.Time { return now })
		got := poll(t, ctx, 1, func(*http.Request) { now = now.AddDate(10, 0, 0) })
		if got.Code != http.StatusForbidden || bytes.Contains(got.Body.Bytes(), []byte("shared-choice")) {
			t.Fatalf("expired poll=%d %s", got.Code, got.Body)
		}
	})
	t.Run("refresh commits before issue fields", func(t *testing.T) {
		key := triageRunKey(workspace, "scope-child")
		if !peer.claimTriageRun(key) {
			t.Fatal("expected an idle issue")
		}
		defer peer.releaseTriageRun(key)
		reads := 0
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if !strings.Contains(q, "suggestionsThinking") || !strings.Contains(q, "FROM issue_records i") {
				return
			}
			reads++
			if reads == 1 {
				err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.triage_refresh", "", nil, func(data *domain.Bootstrap) error {
					issue, err := issueByID(data, "scope-child")
					if err != nil {
						return err
					}
					now := time.Now().UTC()
					issue.SuggestionsGeneratedAt, issue.SuggestionsThinking = &now, "Fresh thinking"
					data.IssueSuggestions = []domain.IssueSuggestion{{ID: "fresh-choice", IssueID: issue.ID, State: "active", Type: "label", SuggestedLabelID: "scope-label"}}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
		})
		got := poll(t, ctx, 1, nil)
		body := got.Body.String()
		if reads != 2 || got.Code != http.StatusOK || !strings.Contains(body, "Fresh thinking") || !strings.Contains(body, "fresh-choice") ||
			strings.Contains(body, "shared-choice") || !strings.Contains(body, `"pending":true`) {
			t.Fatalf("issue reads=%d poll=%d %s", reads, got.Code, body)
		}
	})
	denied := get(func(r *http.Request) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.Logout(t.Context(), cookie.Value); err != nil {
			t.Fatal(err)
		}
	})
	if denied.Code != http.StatusForbidden || bytes.Contains(denied.Body.Bytes(), []byte("choice")) {
		t.Fatalf("signed out before delivery: %d %s", denied.Code, denied.Body)
	}
	behind()
}
