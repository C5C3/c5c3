// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package tls manages TLS certificates and trust for CobaltCore OpenStack
// operators. EnsureCertificate keeps a cert-manager Certificate resource.
// TrustBundle names the Secret that holds the CA certificates a service trusts:
// ResolveTrustBundle reads it, ApplyToPodSpec mounts it into a pod and points
// SSL_CERT_FILE and REQUESTS_CA_BUNDLE at it, and PodAnnotations rolls the pods
// when it changes. ClientCache gives an operator's own HTTP calls the same
// trust.
package tls
