// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package reconcile

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestPollIntervalConfiguration(t *testing.T) {
	switch os.Getenv("POLL_INTERVAL_TEST_CHILD") {
	case "default":
		if got := PollInterval(30 * time.Second); got != 30*time.Second {
			t.Fatalf("default interval changed: %s", got)
		}
		return
	case "limited":
		if got := PollInterval(30 * time.Second); got != time.Second {
			t.Fatalf("got %s, want 1s", got)
		}
		if got := PollInterval(500 * time.Millisecond); got != 500*time.Millisecond {
			t.Fatalf("shorter default changed: %s", got)
		}
		return
	}

	for _, tc := range []struct {
		name, value, mode string
	}{
		{"default", "", "default"},
		{"limited", "1s", "limited"},
	} {
		//nolint:gosec // G204: the test binary reruns itself with a fixed test name.
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPollIntervalConfiguration$")
		cmd.Env = append(os.Environ(), PollIntervalLimitEnv+"="+tc.value, "POLL_INTERVAL_TEST_CHILD="+tc.mode)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s interval: %v\n%s", tc.name, err, output)
		}
	}

	for _, invalid := range []string{"0s", "-1s", "invalid"} {
		//nolint:gosec // G204: the test binary reruns itself with a fixed test name.
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPollIntervalConfiguration$")
		cmd.Env = append(os.Environ(), PollIntervalLimitEnv+"="+invalid, "POLL_INTERVAL_TEST_CHILD=limited")
		output, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(output), PollIntervalLimitEnv+" must be a positive Go duration") {
			t.Fatalf("invalid interval %q: err=%v, output=%s", invalid, err, output)
		}
	}
}
