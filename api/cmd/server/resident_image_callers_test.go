package main

import (
	"go/ast"
	"go/types"
	"sort"
	"testing"
)

// These accessors require fields that the serving image does not hold.
var decodedImageAccessors = []string{"AccountCollections", "MetadataRecord", "OAuthApplicationsWithLogo"}

// servingReachable follows references from entry points outside the decoded
// image branches identified by the compatibility wrapper guard.
func servingReachable(g *compatWrapperBoundaryGraph) map[string]bool {
	reached := map[string]bool{}
	var queue []string
	for key := range g.funcs {
		if len(g.into[key]) == 0 {
			reached[key] = true
			queue = append(queue, key)
		}
	}
	out := map[string][]int{}
	for index, ref := range g.refs {
		out[ref.from] = append(out[ref.from], index)
	}
	for len(queue) > 0 {
		key := queue[0]
		queue = queue[1:]
		for _, index := range out[key] {
			ref := g.refs[index]
			if ref.offOnly || reached[ref.to] {
				continue
			}
			reached[ref.to] = true
			queue = append(queue, ref.to)
		}
	}
	return reached
}

func TestServingResidentImageAccessorCallers(t *testing.T) {
	g := compatWrapperBoundaryLoad(t, ".")
	reached := servingReachable(g)
	names := map[string]bool{}
	for _, name := range decodedImageAccessors {
		names[name] = true
	}
	var found, uses []string
	for key, fn := range g.funcs {
		var ancestors []ast.Node
		ast.Inspect(fn.decl.Body, func(node ast.Node) bool {
			if node == nil {
				ancestors = ancestors[:len(ancestors)-1]
				return false
			}
			ancestors = append(ancestors, node)
			selector, ok := node.(*ast.SelectorExpr)
			if !ok || !names[selector.Sel.Name] {
				return true
			}
			if ident, ok := selector.X.(*ast.Ident); ok {
				if _, imported := g.info.Uses[ident].(*types.PkgName); imported {
					return true // a type (store.MetadataRecord), not the method
				}
			}
			position := g.fset.Position(selector.Pos())
			use := key + " " + selector.Sel.Name
			uses = append(uses, use)
			if !g.offOnly(ancestors) && reached[key] {
				found = append(found, use+" "+position.String())
			}
			return true
		})
	}
	sort.Strings(found)
	for _, use := range found {
		t.Errorf("serving dispatch reaches an accessor for a decoded image: %s", use)
	}
	if len(uses) == 0 {
		t.Fatal("no decoded image accessor use found; the walk is stale")
	}
}
