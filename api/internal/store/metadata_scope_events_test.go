package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// Every server write narrowed with WithMetadataFields must use an event on
// the metadata-only allowlist. Otherwise the store ignores the field scope,
// loads every issue and content record and replaces them, which once
// deleted issues other servers created while an agent session archive was
// being audited.
func TestMetadataFieldScopedServerWritesUseMetadataOnlyEvents(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "cmd", "server", "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("server sources: %v", err)
	}
	checked := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			var scopedAt token.Pos
			var writes []*ast.CallExpr
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if selector.Sel.Name == "WithMetadataFields" && scopedAt == token.NoPos {
					if pkg, ok := selector.X.(*ast.Ident); ok && pkg.Name == "store" {
						scopedAt = call.Pos()
					}
				}
				if strings.HasPrefix(selector.Sel.Name, "MutateWorkspace") {
					writes = append(writes, call)
				}
				return true
			})
			for _, write := range writes {
				// End includes a scope supplied inline as the context argument.
				if scopedAt == token.NoPos || write.End() <= scopedAt {
					continue
				}
				where := fset.Position(write.Pos())
				if len(write.Args) < 3 {
					t.Errorf("%s: cannot read the event of a field-scoped write", where)
					continue
				}
				events := fieldScopedMutationEvents(fn.Body, write.Args[2])
				if len(events) == 0 {
					t.Errorf("%s: cannot resolve the event of a field-scoped write", where)
				}
				for _, event := range events {
					checked++
					if event == "team.updated" && filepath.Base(path) == "main.go" && fn.Name.Name == "updateTeam" {
						t.Run(event, checkTeamUpdateFieldScope)
					} else if !metadataOnlyMutation(event, nil) && !metadataTeamMutation(event, nil) {
						t.Errorf("%s: %s is written with WithMetadataFields but is not on the metadata-only allowlist", where, event)
					}
				}
			}
		}
	}
	if checked < 10 {
		t.Fatalf("checked only %d field-scoped writes", checked)
	}
}

// Only the typed route payload declares the separate privacy cleanup.
// Untyped callbacks still need the full writer outside display edits.
func checkTeamUpdateFieldScope(t *testing.T) {
	const event = "team.updated"
	ctx := WithMetadataFields(t.Context(), "teams", "teamSettings", "teamMembers", "users")
	repo := &SQLiteStore{}
	key, private, retired := "NEW", true, false
	for _, input := range []domain.TeamMutationInput{
		{}, {Key: &key}, {Private: &private}, {Retired: &retired}, {SubTeamAction: "detach"},
		{Key: &key, Private: &private, Retired: &retired, SubTeamAction: "retire"},
	} {
		if !metadataOnlyMutation(event, input) || metadataTeamMutation(event, input) {
			t.Fatalf("unexpected PATCH dispatch for %+v", input)
		}
		fields := repo.coldLegacyMutationFields(ctx, event, input)
		for _, name := range []string{"teams", "teamSettings", "users", "teamMembers"} {
			if !slices.Contains(fields, name) {
				t.Fatalf("team PATCH missing %s", name)
			}
		}
		for _, name := range []string{"states", "labels", "projects"} {
			if slices.Contains(fields, name) != (input.Private != nil && *input.Private) {
				t.Fatalf("unexpected issue reference %s selection for %+v", name, input)
			}
		}
	}
	for _, test := range []struct {
		name    string
		payload map[string]any
		scoped  bool
	}{
		{"display", map[string]any{"Name": "Renamed", "Color": "blue", "Icon": "flag"}, true},
		{"identifier", map[string]any{"Name": "Renamed", "Key": "NEW"}, false},
		{"privacy", map[string]any{"Name": "Renamed", "private": true}, false},
		{"retirement", map[string]any{"Name": "Renamed", "retired": false}, false},
		{"sub-team action", map[string]any{"Name": "Renamed", "subTeamAction": "detach"}, false},
		{"empty", nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := metadataOnlyMutation(event, test.payload); got != test.scoped {
				t.Errorf("metadata-only writer = %t, want %t", got, test.scoped)
			}
			if got := metadataTeamMutation(event, test.payload); got != test.scoped {
				t.Errorf("team metadata writer = %t, want %t", got, test.scoped)
			}
			if fields := repo.coldLegacyMutationFields(ctx, event, test.payload); (len(fields) > 0) != test.scoped {
				t.Errorf("cold read fields = %v, want scoped = %t", fields, test.scoped)
			}
		})
	}
}

func fieldScopedMutationEvents(body *ast.BlockStmt, arg ast.Expr) []string {
	values := []ast.Expr{arg}
	if id, ok := ast.Unparen(arg).(*ast.Ident); ok {
		if id.Obj == nil {
			return nil
		}
		values = nil
		if decl, ok := id.Obj.Decl.(*ast.ValueSpec); ok && len(decl.Names) == len(decl.Values) {
			for index, name := range decl.Names {
				if name.Obj == id.Obj {
					values = append(values, decl.Values[index])
				}
			}
		}
		// Check every assignment to the same binding before the write.
		ast.Inspect(body, func(node ast.Node) bool {
			if node == nil || node.Pos() >= arg.Pos() {
				return false
			}
			if stmt, ok := node.(*ast.AssignStmt); ok {
				for index, lhs := range stmt.Lhs {
					if name, ok := lhs.(*ast.Ident); ok && name.Obj == id.Obj {
						var value ast.Expr
						if (stmt.Tok == token.ASSIGN || stmt.Tok == token.DEFINE) && len(stmt.Lhs) == len(stmt.Rhs) {
							value = stmt.Rhs[index]
						}
						values = append(values, value)
					}
				}
			}
			return true
		})
	}
	var events []string
	for _, value := range values {
		literal, ok := ast.Unparen(value).(*ast.BasicLit)
		if !ok || literal.Kind != token.STRING {
			return nil
		}
		event, err := strconv.Unquote(literal.Value)
		if err != nil {
			return nil
		}
		events = append(events, event)
	}
	return events
}
