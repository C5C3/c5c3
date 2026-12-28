// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"testing"

	"github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// RejectedOption is an option admission refuses in an extraConfig. Section is empty for a
// setting of the dashboard. Owner is the field the message names.
type RejectedOption struct {
	Section, Key, Value, Owner string
}

// ExpectRejectedOptions asserts that webhook refuses each option on create, keeps it with
// a warning on an update of an object that carries it, and refuses another value on that
// update. newCR returns a valid object whose field path holds only the option.
func ExpectRejectedOptions[T runtime.Object](
	t *testing.T, webhook admission.Validator[T], path string, newCR func(section, key, value string) T,
	options ...RejectedOption,
) {
	t.Helper()
	for _, o := range options {
		t.Run(o.Section+"/"+o.Key, func(t *testing.T) {
			g := gomega.NewWithT(t)
			at := path
			if o.Section != "" {
				at += "[" + o.Section + "]"
			}
			refused := gomega.MatchError(
				gomega.ContainSubstring(at + "[" + o.Key + "]: Forbidden: " + o.Key + " is managed via " + o.Owner + " and must not be set in extraConfig"))

			stored := newCR(o.Section, o.Key, o.Value)
			_, err := webhook.ValidateCreate(t.Context(), stored)
			g.Expect(err).To(refused)

			warnings, err := webhook.ValidateUpdate(t.Context(), stored, newCR(o.Section, o.Key, o.Value))
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(warnings).To(gomega.ContainElement(gomega.And(
				gomega.ContainSubstring(at+"["+o.Key+"]"),
				gomega.ContainSubstring(o.Key+" is managed via "+o.Owner+" and is no longer accepted in extraConfig"))))

			_, err = webhook.ValidateUpdate(t.Context(), stored, newCR(o.Section, o.Key, "another value"))
			g.Expect(err).To(refused)
		})
	}
}
