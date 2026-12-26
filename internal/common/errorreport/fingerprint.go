// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package errorreport

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	// serviceAccountName matches the user name of a ServiceAccount. The group is
	// the name of the ServiceAccount.
	serviceAccountName = regexp.MustCompile(`system:serviceaccount:[^:]+:([a-z0-9.-]+)`)

	uuidPattern   = regexp.MustCompile(`\b[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}\b`)
	ipv4Pattern   = regexp.MustCompile(`\b[0-9]{1,3}(?:\.[0-9]{1,3}){3}\b`)
	hexPattern    = regexp.MustCompile(`\b[0-9a-f]{8,}\b`)
	numberPattern = regexp.MustCompile(`[0-9]{4,}`)
)

// normalize returns message without the parts that differ between resources and
// between attempts, so that the same error of many resources has one text. name
// and namespace are those of the request, operatorNamespace is the namespace of
// the operator pod. An empty one replaces nothing.
//
// Digit runs of up to three digits stay: the statuses 401 and 503 are two
// errors.
func normalize(message, name, namespace, operatorNamespace string) string {
	names := []placeholder{
		{name, "<name>"},
		{namespace, "<namespace>"},
		{operatorNamespace, "<operator-namespace>"},
	}
	names = slices.DeleteFunc(names, func(p placeholder) bool { return p.text == "" })
	// The longest first, so that a CR called keystone does not match inside the
	// namespace keystone-system. The sort is stable: of two equal texts the
	// earlier one wins.
	slices.SortStableFunc(names, func(a, b placeholder) int { return cmp.Compare(len(b.text), len(a.text)) })

	// The API server names the ServiceAccount of the operator in every forbidden
	// error. Its name is the same for all resources, and a CR called keystone
	// must not match inside keystone-operator.
	var b strings.Builder
	rest := 0
	for _, m := range serviceAccountName.FindAllStringSubmatchIndex(message, -1) {
		b.WriteString(replaceNames(message[rest:m[2]], names))
		b.WriteString(message[m[2]:m[3]])
		rest = m[3]
	}
	b.WriteString(replaceNames(message[rest:], names))

	out := uuidPattern.ReplaceAllString(b.String(), "<uuid>")
	out = ipv4Pattern.ReplaceAllString(out, "<ip>")
	out = hexPattern.ReplaceAllStringFunc(out, func(word string) string {
		if strings.ContainsAny(word, "0123456789") {
			return "<hex>"
		}
		return word
	})
	return numberPattern.ReplaceAllString(out, "<n>")
}

// placeholder is a text and what replaces it.
type placeholder struct{ text, replacement string }

// replaceNames replaces every occurrence of names in one pass over message, so
// that no name matches inside a replacement. At each position the first name
// that matches wins.
func replaceNames(message string, names []placeholder) string {
	var b strings.Builder
	for i := 0; i < len(message); {
		n := slices.IndexFunc(names, func(p placeholder) bool { return occursAt(message, i, p.text) })
		if n < 0 {
			b.WriteByte(message[i])
			i++
			continue
		}
		b.WriteString(names[n].replacement)
		i += len(names[n].text)
	}
	return b.String()
}

// occursAt reports whether message names text at position i. A letter or a digit
// next to the text makes it part of a longer word. A text directly after a dot
// is part of a longer name, such as the API group
// keystones.keystone.openstack.c5c3.io, unless it is the namespace in the host
// name of a Service, which .svc follows.
func occursAt(message string, i int, text string) bool {
	after, found := strings.CutPrefix(message[i:], text)
	if !found {
		return false
	}
	prev, _ := utf8.DecodeLastRuneInString(message[:i])
	next, _ := utf8.DecodeRuneInString(after)
	if isWordRune(prev) || isWordRune(next) {
		return false
	}
	return prev != '.' || strings.HasPrefix(after, ".svc")
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
