package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// disconnectingWriter ends the request's context with the answer, as a client
// does that closes the connection at once.
type disconnectingWriter struct {
	*httptest.ResponseRecorder
	disconnect context.CancelFunc
}

func (w disconnectingWriter) Write(body []byte) (int, error) {
	defer w.disconnect()
	return w.ResponseRecorder.Write(body)
}

// The last use of a credential is recorded after the answer, also when the
// client is gone by then.
func TestCredentialUseIsRecordedAfterADisconnect(t *testing.T) {
	f := mcpApplicationFixtureOf(applicationHTTPFixtureOn(t, selectedFixtureStore(t))).authorize(t)
	created := authRequest[struct {
		Secret string `json:"secret"`
	}](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": "Reader", "scopes": []string{"read"}}, f.workspace, http.StatusCreated)
	used := func() int {
		t.Helper()
		data, ok := f.s.store.WorkspaceMetadataFields(f.workspace, "apiKeys")
		if !ok {
			t.Fatal("no workspace")
		}
		count := 0
		for _, key := range data.APIKeys {
			if key.LastUsedAt != nil {
				count++
			}
		}
		return count
	}
	before := used()
	for _, item := range []struct{ method, path, token, body string }{
		{http.MethodPost, "/mcp", f.adminB.AccessToken, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`},
		{http.MethodGet, "/api/viewer", created.Secret, ""},
	} {
		ctx, disconnect := context.WithCancel(t.Context())
		request := httptest.NewRequestWithContext(ctx, item.method, f.host.URL+item.path, strings.NewReader(item.body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+item.token)
		request.Header.Set("X-Workspace-Key", f.workspace)
		answer := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(disconnectingWriter{answer, disconnect}, request)
		if answer.Code != http.StatusOK || ctx.Err() == nil {
			t.Fatalf("%s: status=%d disconnected=%t", item.path, answer.Code, ctx.Err() != nil)
		}
		disconnect()
		for deadline := time.Now().Add(5 * time.Second); used() == before && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
		}
		if got := used(); got != before+1 {
			t.Errorf("%s: %d credentials with a last use, want %d", item.path, got, before+1)
		}
		before = used()
	}
}
