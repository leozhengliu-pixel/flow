package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// The paged issue bootstrap sends previews in place of project descriptions
// and document bodies. With file URL signing on, an upload link in a preview
// is signed like the body's, and a link the preview cut ends before the link:
// a partial upload name is no file the signer can authorize, so it would
// otherwise reach the client unsigned.
func TestPagedIssueBootstrapPreviewsSignUploadLinks(t *testing.T) {
	const signingKey = "paged-preview-signing-fixture"
	t.Setenv("FLOW_FILE_URL_SIGNING_KEY", signingKey)
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			early := func(name string) string {
				return "![early](/uploads/" + name + ") " + strings.Repeat("early body ", 200)
			}
			// The 400-rune cut lands inside the link: 377 runes, " ![cut](",
			// then 15 runes of "/uploads/...".
			lead := strings.Repeat("word ", 75) + "xx"
			straddle := func(name string) string {
				return lead + " ![cut](/uploads/" + name + ") " + strings.Repeat("tail ", 200)
			}
			if len([]rune(lead+" ![cut](/uploads/"))+3 > store.ResourceBodyPreviewRunes || len([]rune(lead+" ![cut](/uploads/preview-straddle-project.png")) <= store.ResourceBodyPreviewRunes {
				t.Fatal("the straddling link does not cross the preview cut")
			}
			projects := map[string]string{
				"preview-early-project":    early("preview-early-project.png"),
				"preview-straddle-project": straddle("preview-straddle-project.png"),
			}
			documents := map[string]string{
				"preview-early-document":    early("preview-early-document.png"),
				"preview-straddle-document": straddle("preview-straddle-document.png"),
			}
			stamp := time.Date(2026, time.December, 10, 1, 2, 3, 0, time.UTC)
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "preview_signing.seed", "", nil, func(data *domain.Bootstrap) error {
				for id, description := range projects {
					data.Projects = append(data.Projects, domain.Project{ID: id, Name: id, TeamIDs: []string{team}, Description: description,
						CommentAttachments: []domain.Attachment{{ID: id + "-attachment", URL: "/uploads/" + id + ".png", Title: id + ".png"}}})
				}
				for id, content := range documents {
					data.Documents = append(data.Documents, domain.Document{ID: id, SlugID: id, Title: id, Content: content, Creator: data.Viewer,
						ProjectIDs: []string{}, TeamIDs: []string{team}, CreatedAt: stamp, UpdatedAt: stamp,
						Attachments: []domain.Attachment{{ID: id + "-attachment", URL: "/uploads/" + id + ".png", Title: id + ".png"}}})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			signedLink := regexp.MustCompile(`\(([^()\s]+)\)`)
			for _, mode := range []struct {
				name, cache string
				source      *store.SQLiteStore
			}{{"flag-off", "0", repo}, {"bounded", "0", view}, {"resident", "268435456", view}} {
				t.Run(mode.name, func(t *testing.T) {
					t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", mode.cache)
					host := f.host
					if mode.source != repo {
						host = httptest.NewServer(newTestHandler(t, &server{store: mode.source, uploadPath: t.TempDir()}))
						t.Cleanup(host.Close)
					}
					r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, host.URL+"/api/issue-records/bootstrap", nil)
					if err != nil {
						t.Fatal(err)
					}
					r.Header.Set("X-Workspace-Key", workspace)
					r.Header.Set("X-Flow-File-Urls-Expire-In", "3600")
					response, err := f.admin.Do(r)
					if err != nil {
						t.Fatal(err)
					}
					raw, err := io.ReadAll(response.Body)
					_ = response.Body.Close()
					if err != nil || response.StatusCode != http.StatusOK {
						t.Fatalf("status=%d read=%v", response.StatusCode, err)
					}
					if strings.Contains(string(raw), "/uploads/previe") {
						t.Fatal("an unsigned or partial upload link reached the client")
					}
					var data domain.Bootstrap
					if err := json.Unmarshal(raw, &data); err != nil {
						t.Fatal(err)
					}
					check := func(kind, id, body, preview string, omitted bool, rest string, record any) {
						t.Helper()
						if !omitted || rest != "" {
							t.Fatalf("%s %s kept its body or lost its omitted marker", kind, id)
						}
						// No field of the record carries an unsigned upload link.
						if encoded, err := json.Marshal(record); err != nil || strings.Contains(string(encoded), "/uploads/") {
							t.Fatalf("%s %s sent an unsigned upload link: %s", kind, id, encoded)
						}
						cut := string([]rune(body)[:store.ResourceBodyPreviewRunes])
						if strings.HasPrefix(id, "preview-straddle-") {
							// The preview ends before the cut link and keeps the text before it.
							if !strings.HasPrefix(cut, preview) || !strings.HasPrefix(preview, lead) || strings.Contains(preview, "/uploads") || strings.Contains(preview, "](") || strings.Contains(preview, "/api/files/signed/") {
								t.Fatalf("%s %s preview kept a cut link: %q", kind, id, preview)
							}
							return
						}
						match := signedLink.FindStringSubmatch(preview)
						if match == nil {
							t.Fatalf("%s %s preview lost its link: %q", kind, id, preview)
						}
						parsed, err := url.Parse(match[1])
						if err != nil {
							t.Fatal(err)
						}
						expires, err := strconv.ParseInt(parsed.Query().Get("expires"), 10, 64)
						want := signedFileURLFor([]byte(signingKey), host.URL, id+".png", time.Unix(expires, 0), fileSigner{Subject: f.data.Viewer.ID, Workspace: workspace})
						if err != nil || preview != strings.Replace(cut, "/uploads/"+id+".png", want, 1) {
							t.Fatalf("%s %s preview link is not the signed link: %q", kind, id, preview)
						}
					}
					for id, description := range projects {
						index := slices.IndexFunc(data.Projects, func(project domain.Project) bool { return project.ID == id })
						if index < 0 {
							t.Fatalf("paged bootstrap lost project %s", id)
						}
						project := data.Projects[index]
						check("project", id, description, project.DescriptionPreview, project.DescriptionOmitted, project.Description, project)
					}
					for id, content := range documents {
						index := slices.IndexFunc(data.Documents, func(document domain.Document) bool { return document.ID == id })
						if index < 0 {
							t.Fatalf("paged bootstrap lost document %s", id)
						}
						document := data.Documents[index]
						check("document", id, content, document.ContentPreview, document.ContentOmitted, document.Content, document)
					}
				})
			}
		})
	}
}
