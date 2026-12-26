// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/onsi/gomega"
)

// recordingTB collects the errors a helper reports instead of failing the test.
type recordingTB struct {
	testing.TB
	errors []string
}

func (r *recordingTB) Helper() {}

func (r *recordingTB) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func TestAssertControllersReportErrors(t *testing.T) {
	const wrapped = `package controller

func setup(b builder, r reconciler) error {
	return b.Named("x").
		Complete(errorreport.Reconciler("Keystone", commonmulticluster.LocalReconciler(r)))
}
`
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{name: "a wrapped controller", files: map[string]string{"a.go": wrapped}},
		{
			name: "a controller without the wrapper",
			files: map[string]string{
				"a.go": wrapped,
				"b.go": "package controller\n\nfunc setup2(b builder, r reconciler) error {\n\treturn b.Named(\"y\").\n\t\tComplete(r)\n}\n",
			},
			want: []string{"b.go:5:3: pass the reconciler through errorreport.Reconciler"},
		},
		{
			name: "a wrapper of another package",
			files: map[string]string{
				"a.go": "package controller\n\nfunc setup(b builder, r reconciler) error { return b.Complete(metrics.Reconciler(\"Keystone\", r)) }\n",
			},
			want: []string{"a.go:3:54: pass the reconciler through errorreport.Reconciler"},
		},
		{
			name: "the builder of a webhook",
			files: map[string]string{
				"a.go":       wrapped,
				"webhook.go": "package controller\n\nfunc hook(b builder) error { return b.Complete() }\n",
			},
		},
		{
			name: "a controller that only a test registers",
			files: map[string]string{
				"a.go":      wrapped,
				"a_test.go": "package controller\n\nfunc start(b builder, r reconciler) error { return b.Complete(r) }\n",
			},
		},
		{
			name:  "a directory without a controller",
			files: map[string]string{"webhook.go": "package controller\n\nfunc hook(b builder) error { return b.Complete() }\n"},
			want:  []string{"registers no controller"},
		},
		{name: "an empty directory", want: []string{"registers no controller"}},
		{
			name:  "a file that does not parse",
			files: map[string]string{"a.go": wrapped, "b.go": "package"},
			want:  []string{"parsing "},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			dir := t.TempDir()
			for name, content := range tc.files {
				g.Expect(os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)).To(gomega.Succeed())
			}
			rec := &recordingTB{TB: t}

			AssertControllersReportErrors(rec, dir)

			g.Expect(rec.errors).To(gomega.HaveLen(len(tc.want)))
			for i, want := range tc.want {
				g.Expect(rec.errors[i]).To(gomega.ContainSubstring(want))
			}
		})
	}
}
