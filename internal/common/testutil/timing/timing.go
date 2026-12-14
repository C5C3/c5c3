// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package timing logs how long the tasks of an integration test take, such as
// an envtest start or a wait for a status condition, so a slow test can be
// broken down below the test and subtest durations go test reports.
//
// Each task logs one line through t.Logf, which go test -v prints and which is
// attributed to the test that ran the task:
//
//	[timing] <task>: <seconds>s
//
// hack/test-timing-report.py reads these lines out of a go test -v log and
// renders them next to the test durations. Tasks may nest (a wait inside a
// setup), so their durations overlap and are not meant to be added up.
package timing

import (
	"testing"
	"time"
)

// Prefix opens every timing line. hack/test-timing-report.py matches it.
const Prefix = "[timing]"

// Track starts timing the named task of t and returns the function that ends
// it and logs the elapsed time. Deferring the returned function also logs the
// task of a test that fails inside it:
//
//	defer timing.Track(t, "wait for Ready")()
func Track(t testing.TB, task string) func() {
	t.Helper()
	start := time.Now()
	return func() {
		t.Helper()
		Log(t, task, time.Since(start))
	}
}

// Log logs a task that took elapsed, for a task whose end is not a function
// return, such as a teardown measured inside a t.Cleanup.
func Log(t testing.TB, task string, elapsed time.Duration) {
	t.Helper()
	t.Logf("%s %s: %.3fs", Prefix, task, elapsed.Seconds())
}
