package store

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Keep the scan predicates independent of the projection's lookup tables.
// The fixture has one readable issue and only review and release preferences.
func pagedProjectionByScan(src domain.Bootstrap, userID, issueID string) domain.Bootstrap {
	out := domain.Bootstrap{
		Reviews: src.Reviews[:0:0], Releases: src.Releases[:0:0],
		Favorites: src.Favorites[:0:0], Subscriptions: src.Subscriptions[:0:0],
	}
	hidden := func(id string) bool { return id != issueID }
	for _, release := range src.Releases {
		if release.PipelineID != "" && !slices.ContainsFunc(src.ReleasePipelines, func(p domain.ReleasePipeline) bool { return p.ID == release.PipelineID }) {
			continue
		}
		release.IssueIDs = slices.DeleteFunc(release.IssueIDs, hidden)
		out.Releases = append(out.Releases, release)
	}
	for _, review := range src.Reviews {
		if len(review.IssueIDs) > 0 && !slices.Contains(review.IssueIDs, issueID) {
			continue
		}
		review.IssueIDs = slices.DeleteFunc(review.IssueIDs, hidden)
		maps.DeleteFunc(review.IssueLinkTypes, func(id, _ string) bool { return hidden(id) })
		review.TeamReviewers = slices.DeleteFunc(review.TeamReviewers, func(id string) bool {
			return !slices.ContainsFunc(src.Teams, func(team domain.Team) bool { return team.ID == id })
		})
		review.Favorite = slices.ContainsFunc(src.Favorites, func(item domain.Favorite) bool {
			return item.UserID == userID && item.ResourceType == "review" && (item.ResourceID == review.ID || item.ResourceID == review.SlugID)
		})
		out.Reviews = append(out.Reviews, review)
	}
	for _, kind := range []string{"review", "release"} {
		visible := func(id string) bool {
			if kind == "review" {
				return slices.ContainsFunc(out.Reviews, func(r domain.CodeReview) bool { return r.ID == id || r.SlugID == id })
			}
			return slices.ContainsFunc(out.Releases, func(r domain.Release) bool { return r.ID == id })
		}
		for _, item := range src.Favorites {
			if item.UserID == userID && item.ResourceType == kind && visible(item.ResourceID) {
				out.Favorites = append(out.Favorites, item)
			}
		}
		for _, item := range src.Subscriptions {
			if item.UserID == userID && item.ResourceType == kind && visible(item.ResourceID) {
				out.Subscriptions = append(out.Subscriptions, item)
			}
		}
	}
	return out
}

func populatePagedProjection(data *domain.Bootstrap, userID, otherID, issueID string, linked bool) {
	for i := range 100 {
		data.Teams = append(data.Teams, domain.Team{ID: fmt.Sprintf("team%d", i)})
		data.ReleasePipelines = append(data.ReleasePipelines, domain.ReleasePipeline{ID: fmt.Sprintf("pipe%d", i)})
	}
	for i := range 1200 {
		r := domain.CodeReview{ID: fmt.Sprintf("r%d", i), SlugID: fmt.Sprintf("slug%d", i), Favorite: true}
		switch i % 4 {
		case 0:
			r.SlugID = fmt.Sprintf("r%d", i+1)
			r.TeamReviewers = []string{"team99", "hidden", "team99"}
		case 1:
			r.TeamReviewers, r.IssueIDs = []string{}, []string{}
		case 2:
			if linked {
				r.IssueIDs = []string{"missing", issueID}
				r.IssueLinkTypes = map[string]string{"missing": "fixes", issueID: "links"}
			}
		case 3:
			if linked {
				r.IssueIDs = []string{"missing"}
			}
		}
		data.Reviews = append(data.Reviews, r)
	}
	for i := range 1000 {
		r := domain.Release{ID: fmt.Sprintf("v%d", i), SlugID: "version", PipelineID: []string{"", "pipe99", "removed", "private"}[i%4]}
		if linked {
			r.IssueIDs = []string{issueID, "missing"}
		}
		data.Releases = append(data.Releases, r)
	}
	targets := []struct{ kind, id string }{
		{"review", "r1"}, {"review", "slug2"}, {"review", "r1"}, {"review", "r3"},
		{"review", "r5"}, {"review", "r1198"}, {"review", "missing"},
		{"release", "v997"}, {"release", "v998"}, {"release", "version"}, {"release", "r6"},
	}
	for i := range 10000 {
		target := targets[i%len(targets)]
		user := userID
		if i >= 1000 || target.id == "r5" {
			user = otherID
		}
		id := fmt.Sprint(i)
		data.Favorites = append(data.Favorites, domain.Favorite{ID: id, UserID: user, ResourceType: target.kind, ResourceID: target.id})
		if i < 2*len(targets) {
			data.Subscriptions = append(data.Subscriptions, domain.Subscription{ID: id, UserID: user, ResourceType: target.kind, ResourceID: target.id})
		}
	}
	data.Subscriptions = append(data.Subscriptions, domain.Subscription{ID: "subscription-only", UserID: userID, ResourceType: "review", ResourceID: "r6"})
}

func TestPagedWorkspaceProjectionDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	team := f.data.Teams[0]
	viewer := bootstrapProjectionReadJoin(t, f, "member", []string{team.ID})
	now := time.Now().UTC()
	issue := domain.Issue{ID: "linked", Identifier: "LINK-1", Number: 1, Version: 1, Team: team, Creator: viewer, CreatedAt: now, UpdatedAt: now}
	if err := f.ImportIssues(t.Context(), f.data.Workspace.URLKey, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"nil", "empty", "unlinked", "linked"} {
		t.Run(mode, func(t *testing.T) {
			data := domain.Bootstrap{Workspace: f.data.Workspace}
			if mode == "empty" {
				data.Reviews, data.Releases = []domain.CodeReview{}, []domain.Release{}
				data.Favorites, data.Subscriptions = []domain.Favorite{}, []domain.Subscription{}
			}
			if mode == "linked" || mode == "unlinked" {
				populatePagedProjection(&data, viewer.ID, f.data.Viewer.ID, issue.ID, mode == "linked")
			}
			// The scan sees the public rows. The real projection must first filter the private ones.
			want := pagedProjectionByScan(cloneBootstrap(data), viewer.ID, issue.ID)
			data.Teams = append(data.Teams, domain.Team{ID: "hidden", Private: true})
			data.ReleasePipelines = append(data.ReleasePipelines, domain.ReleasePipeline{ID: "private", TeamIDs: []string{"hidden"}})
			got, err := f.pagedWorkspaceProjection(t.Context(), data, viewer.ID, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"Reviews", "Releases", "Favorites", "Subscriptions"} {
				a, b := reflect.ValueOf(got).FieldByName(field), reflect.ValueOf(want).FieldByName(field)
				if !reflect.DeepEqual(a.Interface(), b.Interface()) {
					t.Errorf("%s differs from scan (lengths %d/%d, nil %t/%t)", field, a.Len(), b.Len(), a.IsNil(), b.IsNil())
				}
			}
		})
	}
}

// Count collection passes in the projection itself. A scan inside a loop or
// predicate can repeat for every row, even when every lookup misses.
func TestPagedWorkspaceProjectionScanWork(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "issue_query.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var body *ast.BlockStmt
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "pagedWorkspaceProjection" {
			body = fn.Body
		}
	}
	if body == nil {
		t.Fatal("missing pagedWorkspaceProjection")
	}
	// Favorites are visited for issue IDs and once per restored resource kind.
	budget := map[string]int{"favorites": 4, "data.Teams": 1, "data.ReleasePipelines": 1, "data.Reviews": 1, "data.Releases": 1}
	ast.PreorderStack(body, nil, func(n ast.Node, stack []ast.Node) bool {
		var collection string
		switch node := n.(type) {
		case *ast.RangeStmt:
			collection = types.ExprString(node.X)
		case *ast.CallExpr:
			switch types.ExprString(node.Fun) {
			case "slices.Contains", "slices.ContainsFunc", "slices.Index", "slices.IndexFunc":
				collection = types.ExprString(node.Args[0])
			}
		}
		if _, ok := budget[collection]; !ok {
			return true
		}
		budget[collection]--
		for _, parent := range stack {
			switch parent.(type) {
			case *ast.RangeStmt, *ast.ForStmt, *ast.FuncLit:
				t.Errorf("repeated scan of %s", collection)
				return false
			}
		}
		if budget[collection] < 0 {
			t.Errorf("extra pass over %s", collection)
		}
		return true
	})
}
