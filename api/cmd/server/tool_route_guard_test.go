package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// toolRouteChecks run the checks of an API route before the handler.
var toolRouteChecks = map[string]bool{"invokeMCPRoute": true, "invokeMCPRouteFor": true}

// reviewedToolWrites are the functions behind the writing tools that do not
// call a route with its checks themselves, or that also write without one, and
// the check each of them makes. Before you add a function, compare what the
// tool answers with what the API answers for a guest, a person outside the team,
// a person who may only read the issue, and an administrator outside a private
// team.
var reviewedToolWrites = map[string]string{
	"addMCPIssueRelation":         "saveMCPIssue resolves the related issue in the caller's view. createRelation checks both stored issues",
	"attachStoredObject":          "authorizeWrite checks issue access. The write repeats the edit check when the projected issue establishes that role",
	"auditCodingMCPToolCall":      "records a call of a sandbox's tool in the audit log and changes nothing else",
	"createMCPAttachment":         "authorizeWrite checks the issue or document before storing the file",
	"deleteMCPAttachment":         "issue deletion calls its route. Document deletion checks both editors and the documents feature before and during the write",
	"deleteMCPComment":            "mutateAnyComment checks the route and the stored comment",
	"deleteMCPDiffComment":        "reviewCommentToolContext checks visibility and refuses guests. The write checks the review links and the comment author",
	"deleteMCPResource":           "mcpResolveDeletion supplies the route and its handler",
	"finalizeMCPAttachmentUpload": "authorizeWrite checks the issue or document again at finalization",
	"mutateAnyComment":            "authorizeCommentTool checks the route. The write checks the parent for new comments and authorship or moderation for edits and deletions",
	"prepareMCPAttachmentUpload":  "authorizeWrite checks the issue or document before preparing the upload",
	"resolveMCPDiffThread":        "reviewCommentToolContext checks visibility and refuses guests. The write checks the stored review links",
	"runTriageIntelligenceWith":   "refresh and issue writers check issue access. Outside recovery the write can also apply configured automatic actions to issues and relations",
	"saveMCPComment":              "mutateAnyComment checks the route and the stored target",
	"saveMCPDraft":                "the owner is the requester. The tool looks up that owner's drafts and resolves named teams and projects in the caller's view",
	"saveMCPIssue":                "createIssueRecord or updateIssueRecord must accept the issue before link, relation and release writes check their own targets",
	"saveMCPLinkAttachment":       "authorizeWrite checks issue or document access. The document write checks both editors again",
	"saveMCPMilestone":            "the project must be visible at lookup and in the write",
	"saveMCPRelease":              "existing releases and named pipelines are resolved in the caller's projection before the handler and optional timestamp write",
	"startCodingSessionFromTool":  "outside loops the requester needs workspace AI permission and edit access to any named issue. External requests use the approval policy. Loops require code write access",
	"updateMCPIssueRelations":     "saveMCPIssue resolves each named issue in the caller's view. Relation writes check the source and any loaded target",
}

// toolWrites parses the package's non-test sources. handlers are the functions
// that the two switches over the tool names call for each writing tool; writers
// are the functions of the tools that call a handler without its route's checks
// or change the workspace themselves; routed are those that call a route with
// its checks.
func toolWrites(t *testing.T) (handlers map[string][]string, writers, routed map[string]bool) {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	handlers, writers, routed = map[string][]string{}, map[string]bool{}, map[string]bool{}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || toolRouteChecks[fn.Name.Name] {
				continue
			}
			ofTool := strings.Contains(fn.Name.Name, "MCP") || slices.ContainsFunc(fn.Type.Params.List, func(field *ast.Field) bool {
				kind, ok := field.Type.(*ast.Ident)
				return ok && kind.Name == "mcpActor"
			})
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch called := call.Fun.(type) {
				case *ast.Ident:
					writers[fn.Name.Name] = writers[fn.Name.Name] || called.Name == "invokeJSONHandler"
				case *ast.SelectorExpr:
					routed[fn.Name.Name] = routed[fn.Name.Name] || toolRouteChecks[called.Sel.Name]
					// The issue branch uses a route, the document branch calls the writer directly.
					if ofTool && called.Sel.Name == "deleteDocumentAttachment" {
						writers[fn.Name.Name] = true
					}
					if inner, ok := called.X.(*ast.SelectorExpr); ok && ofTool && inner.Sel.Name == "store" && strings.HasPrefix(called.Sel.Name, "Mutate") {
						writers[fn.Name.Name] = true
					}
				}
				return true
			})
			if fn.Name.Name != "callFlowWriteTool" && fn.Name.Name != "runFlowTool" {
				continue
			}
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				clause, ok := node.(*ast.CaseClause)
				if !ok {
					return true
				}
				called := []string{}
				for _, statement := range clause.Body {
					ast.Inspect(statement, func(node ast.Node) bool {
						if call, ok := node.(*ast.CallExpr); ok {
							if method, ok := call.Fun.(*ast.SelectorExpr); ok {
								if receiver, ok := method.X.(*ast.Ident); ok && receiver.Name == "s" {
									called = append(called, method.Sel.Name)
								}
							}
						}
						return true
					})
				}
				for _, value := range clause.List {
					tool := ""
					switch value := value.(type) {
					case *ast.BasicLit:
						tool, _ = strconv.Unquote(value.Value)
					case *ast.Ident:
						if value.Name == "startCodingSessionTool" {
							tool = startCodingSessionTool
						}
					}
					if tool != "" {
						handlers[tool] = append(handlers[tool], called...)
					}
				}
				return true
			})
		}
	}
	return handlers, writers, routed
}

// invokeJSONHandler runs a handler without the checks that stand before its
// route, and a write to the store has none at all. A tool that uses either can
// do more than the API lets the same person do.
func TestEveryWritingToolMakesTheChecksOfItsRoute(t *testing.T) {
	handlers, writers, routed := toolWrites(t)
	used := map[string]bool{}
	tools := 0
	for _, tool := range flowToolContract() {
		if tool.Access != "write" {
			continue
		}
		tools++
		if len(handlers[tool.Name]) == 0 {
			t.Errorf("%s writes, but no case for it was found in callFlowWriteTool or runFlowTool", tool.Name)
		}
		if slices.ContainsFunc(handlers[tool.Name], func(name string) bool { return toolRouteChecks[name] }) {
			continue
		}
		for _, name := range handlers[tool.Name] {
			if routed[name] {
				continue
			}
			used[name] = true
			if reviewedToolWrites[name] == "" {
				t.Errorf("%s (%s) does not call its route with invokeMCPRoute or invokeMCPRouteFor: do so, or add it to reviewedToolWrites with the check it makes", tool.Name, name)
			}
		}
	}
	if tools == 0 {
		t.Fatal("no writing tool found")
	}
	for name, writes := range writers {
		if !writes {
			continue
		}
		used[name] = true
		if reviewedToolWrites[name] == "" {
			t.Errorf("%s writes without the checks of a route: use invokeMCPRoute or invokeMCPRouteFor, or add it to reviewedToolWrites with the check it makes", name)
		}
	}
	for name := range reviewedToolWrites {
		if !used[name] {
			t.Errorf("reviewedToolWrites lists %s, which no longer writes without the checks of a route", name)
		}
	}
}
