// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestEnvTestTiming(t *testing.T) {
	if os.Getenv("NOVA_TEST_TIMING_SUBPROCESS") == "1" {
		func() {
			defer TrackEnvTest(t, "example envtest")()
			t.Cleanup(func() { t.Log("environment cleanup") })
		}()
		return
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestEnvTestTiming$", "-test.v") // #nosec G204 -- rerun this test binary with fixed arguments.
	cmd.Env = append(os.Environ(), "NOVA_TEST_TIMING_SUBPROCESS=1")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run timing test: %v\n%s", err, output)
	}

	log := string(output)
	setup := strings.Index(log, "[timing] example envtest setup:")
	cleanup := strings.Index(log, "environment cleanup")
	teardown := strings.Index(log, "[timing] example envtest teardown:")
	if setup < 0 || cleanup <= setup || teardown <= cleanup {
		t.Fatalf("expected setup, cleanup, and teardown logs in order:\n%s", log)
	}
}
