// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"

	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	"github.com/mariadb-operator/mariadb-operator/v26/pkg/metadata"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

const (
	// databaseServerCertDuration and databaseServerCertRenewBefore are the lifetime
	// the mariadb-operator requests for a certificate and a third of it.
	databaseServerCertDuration    = "2160h"
	databaseServerCertRenewBefore = "720h"
)

// databaseServerNameTooLong reports whether cert-manager refuses the server certificate
// the mariadb-operator requests for the instance. The mariadb-operator takes the first
// DNS name, {name}.{namespace}.svc.cluster.local, as the common name, and cert-manager
// accepts maxCommonNameBytes of it. The ControlPlane requests the certificate of such an
// instance itself (ensureDatabaseServerCertificate).
func databaseServerNameTooLong(instance types.NamespacedName) bool {
	named := &mariadbv1alpha1.MariaDB{ObjectMeta: metav1.ObjectMeta{Namespace: instance.Namespace, Name: instance.Name}}
	return len(named.TLSServerDNSNames()[0]) > maxCommonNameBytes
}

// databaseServerCertName names the Secret the mariadb-operator keeps the server
// certificate of the instance in. A Certificate has the name of its Secret.
func databaseServerCertName(instance string) string {
	return (&mariadbv1alpha1.MariaDB{ObjectMeta: metav1.ObjectMeta{Name: instance}}).TLSServerCertSecretKey().Name
}

// ensureDatabaseServerCertificate requests the server certificate of mariadb from issuer,
// through c.
func (r *ControlPlaneReconciler) ensureDatabaseServerCertificate(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane,
	mariadb *mariadbv1alpha1.MariaDB, issuer cmmeta.IssuerReference,
) error {
	certificate := certManagerObject(certificateGVK, mariadb.Namespace, databaseServerCertName(mariadb.Name))
	if err := r.ensureCertManagerObject(ctx, c, cp, certificate, func(u *unstructured.Unstructured) {
		applyDatabaseServerCertificateSpec(u, mariadb, issuer)
	}); err != nil {
		return fmt.Errorf("requesting the server certificate: %w", err)
	}
	return nil
}

// applyDatabaseServerCertificateSpec makes u request what the mariadb-operator requests
// for mariadb, with the first DNS name that fits as the common name. The clients read the
// DNS names, which are complete. The label makes the mariadb-operator pick up a renewed
// certificate.
func applyDatabaseServerCertificateSpec(u *unstructured.Unstructured, mariadb *mariadbv1alpha1.MariaDB, issuer cmmeta.IssuerReference) {
	names := mariadb.TLSServerDNSNames()
	// The bare name of the Service is among the names, and it always fits.
	commonName := names[slices.IndexFunc(names, func(name string) bool { return len(name) <= maxCommonNameBytes })]
	usages := []string{"digital signature", "key agreement"}
	if !mariadb.IsGaleraEnabled() {
		// A Galera node presents the certificate as a client too.
		usages = append(usages, "key encipherment", "server auth")
	}

	_ = unstructured.SetNestedField(u.Object, databaseServerCertName(mariadb.Name), "spec", "secretName")
	_ = unstructured.SetNestedField(u.Object, commonName, "spec", "commonName")
	_ = unstructured.SetNestedStringSlice(u.Object, names, "spec", "dnsNames")
	_ = unstructured.SetNestedStringSlice(u.Object, usages, "spec", "usages")
	_ = unstructured.SetNestedField(u.Object, databaseServerCertDuration, "spec", "duration")
	_ = unstructured.SetNestedField(u.Object, databaseServerCertRenewBefore, "spec", "renewBefore")
	_ = unstructured.SetNestedField(u.Object, "ECDSA", "spec", "privateKey", "algorithm")
	_ = unstructured.SetNestedField(u.Object, "PKCS1", "spec", "privateKey", "encoding")
	_ = unstructured.SetNestedField(u.Object, int64(256), "spec", "privateKey", "size")
	_ = unstructured.SetNestedStringMap(u.Object, map[string]string{metadata.WatchLabel: ""}, "spec", "secretTemplate", "labels")
	_ = unstructured.SetNestedStringMap(u.Object, map[string]string{
		"group": issuer.Group, "kind": issuer.Kind, "name": issuer.Name,
	}, "spec", "issuerRef")
}
