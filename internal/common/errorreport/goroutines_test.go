// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package errorreport

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onsi/gomega"
)

// Nothing recovers a panic in a goroutine this repository starts itself, so the
// goroutine has to call the panic handlers, or its panic leaves no event. This
// covers every go statement of internal/common and the members of an errgroup,
// which is what RunParallelGroup starts. The envtest helpers in testutil are not
// part of an operator.
func TestEveryGoroutineCallsTheCrashHandlers(t *testing.T) {
	g := gomega.NewWithT(t)
	fset := token.NewFileSet()
	// functions holds the bodies of every declared function by directory and name.
	functions := map[string]*ast.BlockStmt{}
	files := map[string]*ast.File{}
	err := filepath.WalkDir("..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && entry.Name() == "testutil" {
			return filepath.SkipDir
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files[path] = file
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok {
				functions[filepath.Dir(path)+"/"+fn.Name.Name] = fn.Body
			}
		}
		return nil
	})
	g.Expect(err).NotTo(gomega.HaveOccurred())

	started := 0
	for path, file := range files {
		check := func(at token.Pos, fn ast.Expr) {
			started++
			var body *ast.BlockStmt
			switch fn := fn.(type) {
			case *ast.FuncLit:
				body = fn.Body
			case *ast.SelectorExpr:
				body = functions[filepath.Dir(path)+"/"+fn.Sel.Name]
			case *ast.Ident:
				body = functions[filepath.Dir(path)+"/"+fn.Name]
			}
			if !startsWithCrashHandler(body) {
				t.Errorf("%s: the goroutine must start with defer utilruntime.HandleCrash", fset.Position(at))
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.GoStmt:
				check(n.Pos(), n.Call.Fun)
			case *ast.CallExpr:
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Go" && len(n.Args) == 1 {
					check(n.Pos(), n.Args[0])
				}
			}
			return true
		})
	}
	g.Expect(started).To(gomega.BeNumerically(">=", 3), "the walk must find the goroutines of internal/common")
}

// startsWithCrashHandler reports whether the first statement of body defers one
// of the HandleCrash functions of utilruntime.
func startsWithCrashHandler(body *ast.BlockStmt) bool {
	if body == nil || len(body.List) == 0 {
		return false
	}
	stmt, ok := body.List[0].(*ast.DeferStmt)
	if !ok {
		return false
	}
	sel, ok := stmt.Call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "utilruntime" && strings.HasPrefix(sel.Sel.Name, "HandleCrash")
}
