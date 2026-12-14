// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package timing

import (
	"fmt"
	"regexp"
	"strconv"
	"testing"
	"time"
)

// recorder captures what Track logs instead of writing it to the test log.
type recorder struct {
	testing.TB
	lines []string
}

func (r *recorder) Helper() {}

func (r *recorder) Logf(format string, args ...any) {
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
}

// The line shape is the contract with hack/test-timing-report.py.
var timingLine = regexp.MustCompile(`^\[timing\] (.+): ([0-9]+\.[0-9]{3})s$`)

func TestTrack_LogsTheTaskWithItsElapsedSeconds(t *testing.T) {
	r := &recorder{TB: t}

	done := Track(r, "wait for Nova condition Ready=True")
	if len(r.lines) != 0 {
		t.Fatalf("Track logged before the task ended: %q", r.lines)
	}
	time.Sleep(20 * time.Millisecond)
	done()

	if len(r.lines) != 1 {
		t.Fatalf("want one timing line, got %q", r.lines)
	}
	m := timingLine.FindStringSubmatch(r.lines[0])
	if m == nil {
		t.Fatalf("timing line %q does not match %s", r.lines[0], timingLine)
	}
	if m[1] != "wait for Nova condition Ready=True" {
		t.Errorf("task = %q", m[1])
	}
	if seconds, _ := strconv.ParseFloat(m[2], 64); seconds < 0.020 {
		t.Errorf("elapsed %ss is shorter than the 20ms the task slept", m[2])
	}
}
