package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Both current and previous credentials use canonical persisted hashes.
func TestReleaseKeySourceCompatibilityHold(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace := f.data.Workspace.URLKey
		secret := "flow_release_" + idgen.New("sw25-source-")
		hash := secretHash(secret)
		future := time.Now().UTC().Add(time.Hour)
		for _, test := range []struct {
			name     string
			previous bool
			nul      bool
		}{
			{"current-control", false, false},
			{"previous-control", true, false},
			{"current-warm-nul", false, true},
			{"previous-warm-nul", true, true},
		} {
			t.Run(test.name, func(t *testing.T) {
				stored := hash
				if test.nul {
					stored = hash[:8] + "\x00" + hash[8:]
				}
				pipeline := domain.ReleasePipeline{ID: idgen.New("release_pipeline_")}
				if test.previous {
					pipeline.PreviousAccessKeyHash, pipeline.PreviousAccessKeyExpiresAt = stored, &future
				} else {
					pipeline.AccessKeyHash = stored
				}
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "release_pipeline.updated", "", nil, func(data *domain.Bootstrap) error {
					data.ReleasePipelines = []domain.ReleasePipeline{pipeline}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				var canonical domain.ReleasePipeline
				if err := repo.StreamMetadataRecords(t.Context(), workspace, "releasePipelines", func(_ store.RecordKey, input io.Reader) error {
					return json.NewDecoder(input).Decode(&canonical)
				}); err != nil {
					t.Fatal(err)
				}
				if canonical.AccessKeyHash != strings.ReplaceAll(pipeline.AccessKeyHash, "\x00", "") ||
					canonical.PreviousAccessKeyHash != strings.ReplaceAll(pipeline.PreviousAccessKeyHash, "\x00", "") {
					t.Fatal("persistence transformation precondition changed")
				}
				for _, reload := range []bool{false, true} {
					if reload {
						if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
							t.Fatal(err)
						}
					}
					request := httptest.NewRequest(http.MethodGet, "/api/release-ci/releases?limit=0", nil)
					request.Header.Set("Authorization", "Bearer "+secret)
					response := httptest.NewRecorder()
					// Invalid limit follows authentication and precedes every
					// independently pending metadata read and key-use mutation.
					(&server{store: repo}).releaseCIRecentReleases(response, request)
					var body map[string]string
					if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusBadRequest ||
						body["error"] != "limit must be between 1 and 50" || response.Header().Get("Cache-Control") != "no-store" {
						t.Fatalf("reload=%t response=%d %s err=%v", reload, response.Code, response.Body.String(), err)
					}
				}
				if repo.WorkspaceMetadataDecodes() != 0 {
					t.Fatal("source witness decoded complete metadata")
				}
			})
		}
	}
}
