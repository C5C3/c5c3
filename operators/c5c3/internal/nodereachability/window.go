// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package nodereachability

import "k8s.io/apimachinery/pkg/types"

const (
	// windowSize is how many attempts of a pair the agent looks back on.
	windowSize = 30

	// brokenFailures is how many failures among them make the pair broken.
	brokenFailures = 9
)

// pairKey identifies the target of a pair. A pod that gets another IP, or a new pod
// that gets the IP of an old one, is another target and starts with no attempts.
type pairKey struct {
	uid types.UID
	ip  string
}

// window holds the last attempts of one pair, true for a failure. The zero value has
// seen no attempt.
type window struct {
	failures []bool
}

// add records one attempt and drops the oldest one beyond windowSize.
func (w *window) add(failed bool) {
	w.failures = append(w.failures, failed)
	if len(w.failures) > windowSize {
		w.failures = w.failures[1:]
	}
}

// broken reports whether at least brokenFailures of the last attempts failed.
func (w *window) broken() bool {
	count := 0
	for _, failed := range w.failures {
		if failed {
			count++
		}
	}
	return count >= brokenFailures
}
