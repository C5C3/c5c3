// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package reconcile

import (
	"fmt"
	"os"
	"time"
)

// PollIntervalLimitEnv caps the retry interval of dependency readiness polling.
// It does not affect backoffs, deadlines, health checks or periodic resyncs.
const PollIntervalLimitEnv = "POLL_INTERVAL_LIMIT"

var pollIntervalLimit = loadPollIntervalLimit()

func loadPollIntervalLimit() time.Duration {
	value := os.Getenv(PollIntervalLimitEnv)
	if value == "" {
		return 0
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		panic(fmt.Sprintf("%s must be a positive Go duration, got %q", PollIntervalLimitEnv, value))
	}
	return d
}

// PollInterval returns the configured maximum when it is below the default.
func PollInterval(defaultInterval time.Duration) time.Duration {
	if pollIntervalLimit > 0 && pollIntervalLimit < defaultInterval {
		return pollIntervalLimit
	}
	return defaultInterval
}
