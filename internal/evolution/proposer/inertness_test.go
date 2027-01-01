package proposer

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// The package can reach the harness through its read and validation APIs only.
func TestProposerHasNoHarnessWriteDependency(t *testing.T) {
	for _, file := range []string{"proposer.go", "context.go", "diff.go"} {
		src, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		requireOK(t, err)
		for _, imp := range src.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			requireOK(t, err)
			if strings.HasPrefix(path, "ok-gobot/internal/evolution") {
				t.Errorf("%s depends on a sibling or parent evolution package: %s", file, path)
			}
			if path != "ok-gobot/internal/bootstrap" {
				continue
			}
			binding := "bootstrap"
			if imp.Name != nil {
				binding = imp.Name.Name
				if binding == "." {
					t.Fatalf("%s must use qualified bootstrap calls", file)
				}
			}
			ast.Inspect(src, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := sel.X.(*ast.Ident)
				if ok && pkg.Name == binding && sel.Sel.Name != "ReadHarnessDoc" && sel.Sel.Name != "DefaultHarness" && sel.Sel.Name != "ValidateHarnessEdit" {
					t.Errorf("%s uses bootstrap.%s outside the read and validation surface", file, sel.Sel.Name)
				}
				return true
			})
		}
	}
}
