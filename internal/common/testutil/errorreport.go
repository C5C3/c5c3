// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// AssertControllersReportErrors checks that every controller the non-test Go
// files of dir register is wrapped in errorreport.Reconciler: each method call
// named Complete with one argument has to pass a call to that function. A
// controller without it sends no event for its errors, and nothing else notices.
// The Complete of a webhook builder takes no argument and is left alone. It also
// fails when dir registers no controller, so that a wrong path does not pass.
func AssertControllersReportErrors(t testing.TB, dir string) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Errorf("listing the Go files of %s: %v", dir, err)
	}
	fset := token.NewFileSet()
	controllers := 0
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Errorf("parsing %s: %v", path, err)
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}
			complete, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || complete.Sel.Name != "Complete" {
				return true
			}
			controllers++
			if !isErrorReportReconciler(call.Args[0]) {
				t.Errorf("%s: pass the reconciler through errorreport.Reconciler, or its errors leave no event",
					fset.Position(complete.Sel.Pos()))
			}
			return true
		})
	}
	if controllers == 0 {
		t.Errorf("%s registers no controller", dir)
	}
}

// isErrorReportReconciler reports whether expr is a call to
// errorreport.Reconciler.
func isErrorReportReconciler(expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	fn, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := fn.X.(*ast.Ident)
	return ok && pkg.Name == "errorreport" && fn.Sel.Name == "Reconciler"
}
