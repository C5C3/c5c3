// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package messaging

import (
	"net/url"
	"slices"
	"strings"
	"testing"
)

// FuzzRejectTLSQuery checks two properties of RejectTLSQuery for any query. An accepted
// query names none of the TLS options in the split Python uses, which separates the
// options at "&" alone. A refusal never quotes the broker password.
//
// Run with: go test -fuzz=FuzzRejectTLSQuery ./internal/common/messaging/ -fuzztime=30s
func FuzzRejectTLSQuery(f *testing.F) {
	for _, seed := range []string{
		"",
		"heartbeat=60",
		"ssl=0",
		"%73sl=0",
		"ssl=0;x",
		"a=1&ssl_ca_file=/tmp/x",
	} {
		f.Add(seed)
	}

	const password = "s3cr3t-marker"
	f.Fuzz(func(t *testing.T, query string) {
		err := RejectTLSQuery("rabbit://user:" + password + "@broker:5671/?" + query)
		if err != nil {
			if strings.Contains(err.Error(), password) {
				t.Errorf("the refusal of query %q quotes the password: %v", query, err)
			}
			return
		}
		raw, _, _ := strings.Cut(query, "#")
		for option := range strings.SplitSeq(raw, "&") {
			escaped, _, _ := strings.Cut(option, "=")
			name, err := url.QueryUnescape(escaped)
			if err != nil {
				t.Errorf("query %q was accepted with the undecodable option %q", query, escaped)
				continue
			}
			if slices.Contains(rabbitTLSKeys, name) {
				t.Errorf("query %q was accepted although it sets %s", query, name)
			}
		}
	})
}
