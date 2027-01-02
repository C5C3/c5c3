// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package nodereachability

import (
	"testing"

	. "github.com/onsi/gomega"
)

func addAttempts(w *window, count int, failed bool) {
	for range count {
		w.add(failed)
	}
}

func TestWindow_BreaksAtTheNinthFailure(t *testing.T) {
	g := NewWithT(t)
	var w window
	g.Expect(w.broken()).To(BeFalse(), "a pair without attempts is not broken")

	addAttempts(&w, 8, true)
	g.Expect(w.broken()).To(BeFalse())
	w.add(true)
	g.Expect(w.broken()).To(BeTrue())
}

func TestWindow_CountsFailuresBetweenSuccesses(t *testing.T) {
	g := NewWithT(t)
	var w window
	for range 8 {
		w.add(true)
		addAttempts(&w, 2, false)
	}
	g.Expect(w.broken()).To(BeFalse())
	w.add(true)
	g.Expect(w.broken()).To(BeTrue(), "the failures do not have to follow each other")
}

func TestWindow_IsWholeAfter22Successes(t *testing.T) {
	g := NewWithT(t)
	var w window
	addAttempts(&w, 30, true)

	addAttempts(&w, 21, false)
	g.Expect(w.broken()).To(BeTrue(), "9 of the last 30 attempts failed")
	w.add(false)
	g.Expect(w.broken()).To(BeFalse(), "22 of the last 30 attempts succeeded")
	g.Expect(w.failures).To(HaveLen(windowSize))
}
