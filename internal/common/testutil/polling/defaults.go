// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package polling provides helpers for tests that require production polling intervals.
package polling

import (
	"os"
	"os/exec"
	"regexp"
	"testing"

	"github.com/c5c3/cobaltcore/internal/common/reconcile"
)

// RunWithDefaults reruns the calling test without the polling limit when needed.
// The caller must return when it reports that the test was rerun.
func RunWithDefaults(t *testing.T) bool {
	t.Helper()
	if os.Getenv(reconcile.PollIntervalLimitEnv) == "" {
		return false
	}
	//nolint:gosec // G204: the test binary reruns the current test, whose name is regex-quoted.
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$")
	cmd.Env = append(os.Environ(), reconcile.PollIntervalLimitEnv+"=")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("test with default polling: %v\n%s", err, output)
	}
	t.Logf("test with default polling:\n%s", output)
	return true
}
