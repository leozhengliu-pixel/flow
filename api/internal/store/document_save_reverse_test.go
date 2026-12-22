package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// The document has no forward links. Make the committed title depend on
// exactly which reverse links were visible to the successful callback.
func TestDocumentSaveReverseProjects(t *testing.T) {
	for _, mode := range []string{"escaped", "description", "add", "remove", "unrelated", "two-projects"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			config := journalScaleDatabaseConfig(t)
			f := openJournalScaleDatabase(t, config)
			ws := f.data.Workspace.URLKey
			peer, err := OpenDatabaseContext(ctx, config)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			const id = "document_reverse"
			now := time.Now().UTC()
			projects := documentPointProjects(2, 0, now)
			p := &projects[1]
			link := domain.ProjectResource{ID: id, ProjectID: p.ID, Type: "document", Title: "Before", CreatedAt: now}
			if mode == "remove" {
				p.Resources = append(p.Resources, link)
			}
			if mode == "unrelated" {
				// The keyed check must leave existing links on other projects alone.
				other := link
				other.ProjectID = projects[0].ID
				projects[0].Resources = append(projects[0].Resources, other)
			}
			if mode == "description" {
				p.Description = "See " + id
			}
			if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "document.test.seed", "", nil, func(data *domain.Bootstrap) error {
				data.Documents = append(data.Documents, domain.Document{ID: id, SlugID: "reverse", Title: "Before", Creator: f.data.Viewer, Version: 1, CreatedAt: now, UpdatedAt: now})
				data.Projects = append(data.Projects, projects...)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if report, err := f.PrepareBoundedMetadata(ctx); err != nil || !report.Ready {
				t.Fatalf("prepare: %+v %v", report, err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			writeProject := func(value any) {
				t.Helper()
				tx, err := peer.db.BeginTx(ctx, peer.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if mode == "two-projects" {
					projects[0].Description = "Also edited"
					journalScalePut(t, tx, ws, "projects", projects[0].ID, projects[0])
				}
				journalScalePut(t, tx, ws, "projects", p.ID, value)
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "escaped" {
				p.Resources = append(p.Resources, link)
				raw, err := json.Marshal(p)
				if err != nil {
					t.Fatal(err)
				}
				escaped := []byte(`\u0064ocument_reverse`)
				writeProject(json.RawMessage(bytes.ReplaceAll(raw, []byte(id), escaped)))
				if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, p.ID).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				if bytes.Contains(raw, []byte(id)) || !bytes.Contains(raw, escaped) {
					t.Fatal("fixture did not preserve the escaped ID")
				}
			}

			var calls, scans, probes int
			inWindow := false
			request := WithSQLStatementObserver(ContextWithActor(ctx, f.data.Viewer), func(q string) {
				if strings.Contains(q, "FROM workspace_metadata_records p WHERE") && strings.Contains(q, "p.field='projects'") {
					if !strings.Contains(q, "CASE WHEN") {
						t.Error("reverse scan lost the byte filter before JSON decoding")
					}
					if strings.Contains(q, "p.record_key=") {
						probes++
					} else {
						scans++
					}
				}
				// A removed link would also fail the later version lock.
				// Require the reverse check itself to reject the old list.
				if inWindow && mode == "remove" && strings.Contains(q, "SELECT field,record_key,version,deleted FROM record_versions") {
					t.Error("stale reverse list reached version locking")
				}
			})
			request = WithMetadataOutputOwner(withMutationAggregateID(request, id), func(close func()) bool { t.Cleanup(close); return true })
			defer SetResidentWriteBeforeCommitForTesting(func() {
				if calls != 1 {
					return
				}
				switch mode {
				case "add", "two-projects":
					p.Resources = append(p.Resources, link)
				case "remove":
					p.Resources = p.Resources[:len(p.Resources)-1]
				case "unrelated":
					p.Description = "Unrelated edit"
				default:
					return
				}
				writeProject(p)
				inWindow = true
			})()
			want := []bool{mode == "escaped" || mode == "remove"}
			wantScans, wantProbes := 1, 0
			switch mode {
			case "add", "remove":
				want = append(want, mode == "add")
				wantScans, wantProbes = 2, 1
			case "unrelated":
				wantProbes = 1
			case "two-projects":
				// Ambiguous delta. Scan again at the fence, then reprepare.
				want = append(want, true)
				wantScans = 3
			}
			profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: id, EditorSave: true}}
			out := &residentWriteOutcome{}
			handled, err := view.writeResidentDocument(request, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
				inWindow = false
				linked := slices.ContainsFunc(data.Projects, func(project domain.Project) bool { return project.ID == p.ID })
				if mode == "unrelated" && !slices.ContainsFunc(data.Projects, func(project domain.Project) bool { return project.ID == projects[0].ID }) {
					t.Fatal("missing pre-existing reverse link")
				}
				if calls >= len(want) || linked != want[calls] {
					t.Fatalf("callback %d linked=%t, want sequence %v", calls+1, linked, want)
				}
				calls++
				data.Documents[0].Title = fmt.Sprintf("Linked %t", linked)
				return id, nil
			}, false, out)
			if err != nil || !handled || !out.written || calls != len(want) {
				t.Fatalf("handled=%t written=%t callbacks=%d scans=%d probes=%d want=%v err=%v", handled, out.written, calls, scans, probes, want, err)
			}
			if scans != wantScans || probes != wantProbes {
				t.Fatalf("project scans=%d probes=%d, want %d and %d", scans, probes, wantScans, wantProbes)
			}
			var raw []byte
			if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", ws, id).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var stored domain.Document
			if err := json.Unmarshal(raw, &stored); err != nil || stored.Title != fmt.Sprintf("Linked %t", want[len(want)-1]) {
				t.Fatalf("committed title=%q, want final membership from %v, err=%v", stored.Title, want, err)
			}
		})
	}
}
