package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectIssueRootStatements(t *testing.T) {
	t.Run("project", func(t *testing.T) {
		_, p := projectIssueFixture(t)
		checkProjectIssueRootStatements(t, p, p.bind(t))
	})
	t.Run("milestone", func(t *testing.T) {
		f := newIssueRowCopyFixture(t, false)
		state := "ci-state-0"
		p := &issueCreateFixture{store: f.view, data: f.data, input: domain.IssueCreateInput{
			TeamID: f.teamA.ID, StateID: &state, Title: "Milestone issue",
			ProjectID: &f.project.ID, ProjectMilestoneID: &f.milestone.ID,
		}}
		checkProjectIssueRootStatements(t, p, ContextWithActor(t.Context(), f.data.Viewer))
	})
}

func checkProjectIssueRootStatements(t *testing.T, p *issueCreateFixture, ctx context.Context) {
	t.Helper()
	// Count the root reads between planning the physical shape and
	// checking the selected project rows, excluding later viewer checks.
	entered, started, checked, reads := false, false, false, 0
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if !entered || checked {
			return
		}
		if strings.HasPrefix(q, "SELECT LENGTH(") && strings.Contains(q, " FROM workspace_states WHERE ") {
			started = true
		}
		if started && strings.Contains(q, " FROM workspace_states WHERE ") {
			reads++
		}
		if started && strings.Contains(q, " FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND ") {
			checked = true
		}
	})
	if _, err := p.create(ctx, func(data *domain.Bootstrap) error {
		entered = true
		data.Issues[0].ProjectMilestoneID = p.input.ProjectMilestoneID
		return projectIssueCallback(data)
	}); err != nil {
		t.Fatal(err)
	}
	if !checked || reads == 0 || reads > 2 {
		t.Fatalf("project rows checked=%t, root statements=%d, want 1 or 2", checked, reads)
	}
}

func TestProjectIssueRootParity(t *testing.T) {
	_, view, workspace := coldIncrementalFixture(t)
	const split = `{"projects":[],"_flowCollections":{"projects":"array"}}`
	atLimit := split + strings.Repeat(" ", summaryRootLimit-len(split))
	for _, tc := range []struct {
		name, root, suffix string
	}{
		{"missing", `{"other":true}`, ""},
		{"escaped", `{"名":"🌐","pro\u006aects":[],"\u005fflowCollections":{"projec\u0074s":"arr\u0061y"}}`, ""},
		{"nested", `{"other":{"projects":[{}]},"projects":null,"_flowCollections":{"projects":"array"}}`, ""},
		{"mixed", `{"projects":[{"items":[{},[]]}],"_flowCollections":{"projects":"array"}}`, ""},
		{"inline", `{"documents":[` + strings.Repeat(`{"id":"行"},`, 1800) + `{}],"projects":[]}`, ""},
		{"nul", "{\"name\":\"a\x00b\",\"projects\":[]}", ""},
		{"invalidUTF8", "{\"name\":\"\xff\",\"projects\":[]}", ""},
		{"binaryKey", split, "Éx "},
		{"nulKey", split, "\x00physical"},
		{"atLimit", atLimit, ""},
		{"aboveLimit", atLimit + " ", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			tx, err := view.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			key := workspace + "-root" + tc.suffix
			missing := view.dialect == "postgres" && tc.name == "nulKey"
			if !missing {
				// Insert a fresh row so update-time JSON projections do not
				// parse malformed fixture bytes ahead of the reader.
				value := "?"
				if view.dialect == "sqlite" && tc.name == "escaped" {
					value = "CAST(? AS TEXT)"
				}
				query := "INSERT INTO workspace_states(workspace_key,workspace_id,data,updated_at) VALUES(?,?," + value + ",?)"
				if _, err := tx.ExecContext(ctx, query, key, workspace+"-root-id", []byte(tc.root), "now"); err != nil {
					t.Fatal(err)
				}
			}
			// Leave only the parser lease available to exercise the old SQL
			// reader on exactly the same uncommitted bytes.
			plan := func(refuse bool) ([]issueMetadataFieldPlan, error) {
				before := view.MetadataWorkUsedForTesting()
				parser := before + 2<<20
				denied := false
				if refuse {
					defer view.SetMetadataWorkLimitForTesting(parser)()
					budget := view.metadataResidency.work
					observe := func(_ context.Context, size int, refused bool) {
						denied = denied || refused && size == summaryRootLimit
					}
					budget.mu.Lock()
					previous := budget.observeAdmission
					budget.observeAdmission = &observe
					budget.mu.Unlock()
					defer func() {
						budget.mu.Lock()
						budget.observeAdmission = previous
						budget.mu.Unlock()
					}()
				}
				var reads, charged int
				counted := WithSQLStatementObserver(ctx, func(q string) {
					if strings.Contains(q, " FROM workspace_states WHERE ") {
						reads++
						if view.dialect == "mysql" && !strings.Contains(q, "workspace_key=CAST(? AS BINARY)") {
							t.Error("root lookup needs binary workspace equality")
						}
						charged = max(charged, view.MetadataWorkUsedForTesting()-parser)
					}
				})
				plans, err := view.planIssueMetadataFields(counted, tx, key, []RecordKey{{Kind: "projects"}, {Kind: "documents"}})
				if used := view.MetadataWorkUsedForTesting(); used != before {
					t.Fatalf("work after plan=%d, before=%d", used, before)
				}
				switch {
				case missing:
					if reads != 0 || err == nil {
						t.Fatalf("unrepresentable key: reads=%d err=%v", reads, err)
					}
				case refuse || len(tc.root) > summaryRootLimit:
					if denied != (len(tc.root) <= summaryRootLimit) {
						t.Fatalf("optional root charge refused=%t", denied)
					}
					if reads <= 2 || charged != 0 {
						t.Fatalf("streaming: reads=%d extra bytes=%d", reads, charged)
					}
				default:
					if reads != 2 || charged != summaryRootLimit {
						t.Fatalf("root reads=%d charged=%d want 2 and %d", reads, charged, summaryRootLimit)
					}
				}
				return plans, err
			}
			want, oldErr := plan(true)
			got, newErr := plan(false)
			if tc.name == "mixed" && !errors.Is(newErr, ErrBoundedMetadataCoverage) {
				t.Fatalf("mixed shape: %v", newErr)
			}
			if tc.name == "nul" && !errors.Is(newErr, errMetadataCollectionJSON) {
				t.Fatalf("NUL inside string: %v", newErr)
			}
			if !missing && tc.name != "mixed" && tc.name != "nul" && newErr != nil {
				t.Fatal(newErr)
			}
			if !slices.Equal(got, want) || fmt.Sprint(newErr) != fmt.Sprint(oldErr) {
				t.Fatalf("got %v, %v, streamed %v, %v", got, newErr, want, oldErr)
			}
		})
	}
}
