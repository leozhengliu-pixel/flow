package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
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
					if !metadataOnlyMutation(event, nil) && !metadataTeamMutation(event, nil) {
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
