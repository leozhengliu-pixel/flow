package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The hot events resolve their aggregate by key (aggregate_ref.go). Removing
// one from aggregateEventKinds, or changing its kind, brings back the prefix
// table and the whole-image search for it.
var pinnedTypedAggregateEvents = map[string]string{
	"issue.created": "issues", "issue.updated": "issues", "issue.deleted": "issues",
	"issue.batch_updated": aggregateExternal, "issue.suggestions_generated": "issues",
	"comment.created": "issues", "comment.updated": "issues", "comment.deleted": "issues",
	"comment.resolved": "issues", "comment.unresolved": "issues", "comment.reaction_toggled": "issues",
	"project.created": "projects", "project.updated": "projects", "project.deleted": "projects",
	"project.commented": "projects", "project.comment_updated": "projects", "project.comment_deleted": "projects",
	"project.update_created": "projects", "project.milestone_created": "projects", "project.resource_created": "projects",
	"document.created": "documents", "document.updated": "documents", "document.deleted": "documents",
	"document.restored": "documents", "document.comment_created": "documents",
	"integration.updated": "integrationConnections", "integration.connection_tested": "integrationConnections",
	"api_key.created": "apiKeys", "api_key.updated": "apiKeys", "api_key.revoked": "apiKeys",
	"audit.agent_run_mcp": aggregateExternal, "audit.coding_mcp": aggregateExternal, "audit.agent_session": aggregateExternal,
	"audit.workspace_member": "users",
}

// untypedAggregateEvents are hot-class events that keep the legacy
// resolution, and why. A new hot event must be typed or listed here.
var untypedAggregateEvents = map[string]string{
	"audit.chat_integration":       "names a chat binding or an integration connection",
	"document.attachment_created":  "the aggregate is the request's document reference, which may be a slug",
	"document.draft_created":       "names the document; its siblings name the draft",
	"document.draft_updated":       "names a draft record",
	"document.draft_published":     "names a draft record",
	"document.draft_deleted":       "names a draft record",
	"document.permissions_updated": "the share writer derives its own aggregate",
	"integration.disconnected":     "names a connection or a provider",
}

func TestTypedAggregateEventsInventory(t *testing.T) {
	for event, kind := range pinnedTypedAggregateEvents {
		if got := aggregateEventKinds[event]; got != kind {
			t.Errorf("aggregateEventKinds[%q] = %q, want %q", event, got, kind)
		}
	}
	for event, kind := range aggregateEventKinds {
		if _, _, ok := aggregateRefField(kind); !ok {
			t.Errorf("event %q names kind %q, which is not a record collection", event, kind)
		}
		if _, untyped := untypedAggregateEvents[event]; untyped {
			t.Errorf("event %q is both typed and listed as untyped", event)
		}
		id := "id"
		switch event {
		case "integration.updated":
			id = "integration_42"
		case "issue.reaction_toggled", "issue.link_created":
			id = "issue_42"
		}
		if ref := eventAggregateRef(event, id); ref.Kind != kind {
			t.Errorf("eventAggregateRef(%q) = %+v", event, ref)
		}
	}
}

var hotAggregateEvent = regexp.MustCompile(`^(issue|comment|project|document|integration|api_key|audit)\.[a-z_]+$`)

// TestHotAggregateEventInventory scans the API and store writers for hot
// events: literal event arguments of Mutate* calls and literals assigned to
// event/eventType. Each must be typed or listed as untyped.
func TestHotAggregateEventInventory(t *testing.T) {
	found := map[string]string{}
	for _, dir := range []string{".", filepath.Join("..", "..", "cmd", "server")} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			note := func(expr ast.Expr) {
				literal, ok := expr.(*ast.BasicLit)
				if !ok || literal.Kind != token.STRING {
					return
				}
				value, err := strconv.Unquote(literal.Value)
				if err == nil && hotAggregateEvent.MatchString(value) {
					found[value] = fset.Position(literal.Pos()).String()
				}
			}
			eventName := func(expr ast.Expr) bool {
				ident, ok := expr.(*ast.Ident)
				return ok && (ident.Name == "event" || ident.Name == "eventType")
			}
			var body *ast.BlockStmt
			ast.Inspect(file, func(node ast.Node) bool {
				switch node := node.(type) {
				case *ast.FuncDecl:
					body = node.Body
				case *ast.CallExpr:
					name := ""
					switch fun := node.Fun.(type) {
					case *ast.SelectorExpr:
						name = fun.Sel.Name
					case *ast.Ident:
						name = fun.Name
					}
					if strings.HasPrefix(name, "Mutate") {
						for _, arg := range node.Args {
							note(arg)
						}
					}
					// Review fixed workspace write markers separately from record IDs.
					if body != nil && strings.HasPrefix(name, "MutateWorkspace") && !strings.HasSuffix(name, "WithAggregate") && len(node.Args) >= 4 {
						if ident, ok := ast.Unparen(node.Args[3]).(*ast.Ident); ok && (ident.Obj == nil || ident.Obj.Kind != ast.Con) {
							return true
						}
						for _, id := range fieldScopedMutationEvents(body, node.Args[3]) {
							if id == "" || id == "workspace" {
								continue
							}
							for _, event := range fieldScopedMutationEvents(body, node.Args[2]) {
								if strings.HasSuffix(event, ".release_webhook") && strings.HasSuffix(id, ".release_hook") {
									continue // Provider event, outside the workspace batches.
								}
								if eventAggregateRef(event, id).Kind != aggregateExternal {
									t.Errorf("%s: unclassified marker %q for %s", fset.Position(node.Pos()), id, event)
								}
							}
						}
					}
				case *ast.AssignStmt:
					for i, lhs := range node.Lhs {
						if eventName(lhs) && i < len(node.Rhs) {
							note(node.Rhs[i])
						}
					}
				case *ast.ValueSpec:
					for i, name := range node.Names {
						if eventName(name) && i < len(node.Values) {
							note(node.Values[i])
						}
					}
				}
				return true
			})
		}
	}
	if len(found) < 50 {
		t.Fatalf("the scan found only %d hot events; it no longer sees the writers", len(found))
	}
	var unclassified []string
	for event, position := range found {
		if _, typed := aggregateEventKinds[event]; typed {
			continue
		}
		if _, untyped := untypedAggregateEvents[event]; !untyped {
			unclassified = append(unclassified, event+" ("+position+")")
		}
	}
	slices.Sort(unclassified)
	for _, event := range unclassified {
		t.Errorf("hot event %s has no typed aggregate kind: add it to aggregateEventKinds or untypedAggregateEvents", event)
	}
}

// TestAggregateResolutionCallers: writers resolve aggregates through the
// reference functions, which type an event's aggregate from its kind. The
// legacy string-ID entry points stay with their implementations and the
// writers listed here, whose events are not hot.
func TestAggregateResolutionCallers(t *testing.T) {
	legacy := map[string][]string{
		// aggregate_publication.go: the test-only check builds the legacy
		// publication to compare bytes.
		"metadataAggregateResolve(": {"aggregate_closure.go", "aggregate_closure_work.go", "aggregate_ref.go", "aggregate_publication.go"},
		"nativeAggregateEntity(":    {"sqlite.go", "aggregate_ref.go"},
		"aggregateJSONValue(": {"sqlite.go", "team_mutation.go", "favorite_mutation.go", "user_settings_write.go",
			"user_settings_mutation.go", "loop_contract_mutation.go", "coverage_loadtest_seed.go"},
		"aggregatePreviousValues(": {"sqlite.go", "team_mutation.go", "loop_contract_mutation.go", "coverage_loadtest_seed.go"},
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			ident, ok := call.Fun.(*ast.Ident)
			if !ok {
				return true
			}
			if allowed, listed := legacy[ident.Name+"("]; listed && !slices.Contains(allowed, path) {
				t.Errorf("%s calls %s with an untyped aggregate ID; use the reference variant", fset.Position(call.Pos()), ident.Name)
			}
			return true
		})
	}
}
