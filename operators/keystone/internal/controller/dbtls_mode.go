// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package controller — dbtls_mode.go declares the typed condition and reason
// vocabulary of the DatabaseTLSReady status condition. The mapping from a TLS
// mode to the DSN parameters is database.SSLParams.
package controller

//nolint:unused // declared by task 1.3; consumed by the reconcileDatabaseTLS sub-reconciler added in task 3.2.
const (
	conditionTypeDatabaseTLSReady = "DatabaseTLSReady"

	reasonCertificateIssued  = "CertificateIssued"
	reasonCertificatePending = "CertificatePending"
	reasonCertificateError   = "CertificateError"
	reasonNotRequired        = "NotRequired"
	reasonExternallyManaged  = "ExternallyManaged"
	reasonMissingCertRefs    = "MissingCertificateRefs"
)
