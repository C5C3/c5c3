// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"crypto/x509"
	"slices"
	"testing"
)

// FuzzDecodeCertificates decodes documents from Secrets that users write. Without an
// error every block that was begun is a certificate, and the certificates returned
// survive a round trip through the bundle.
func FuzzDecodeCertificates(f *testing.F) {
	ca := newTestCA(f, "seed")
	f.Add([]byte(""))
	f.Add(ca.certPEM)
	f.Add(slices.Concat(ca.certPEM, ca.keyPEM))
	f.Add(ca.certPEM[:80])
	f.Add([]byte("-----BEGIN CERTIFICATE-----\n!!!\n-----END CERTIFICATE-----\n"))
	f.Add([]byte("-----BEGIN CERTIFICATE-----\nanVuaw==\n-----END CERTIFICATE-----\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		certs, err := decodeCertificates(data)
		if begun := bytes.Count(data, []byte("-----BEGIN ")); err == nil && len(certs) != begun {
			t.Fatalf("%d certificates and no error for %d begun blocks in %q", len(certs), begun, data)
		}
		again, err := decodeCertificates(encodeCertificates(certs))
		if err != nil || !slices.EqualFunc(certs, again, (*x509.Certificate).Equal) {
			t.Fatalf("re-encoding %d certificates gave %d: %v", len(certs), len(again), err)
		}
	})
}
