// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// conditionTypeHypervisorTLSReady reports whether the console proxy has the client
// certificate it presents to the hypervisors.
const conditionTypeHypervisorTLSReady = "HypervisorTLSReady"

// The reasons the steps HypervisorTLS and VNCCertificates share.
const (
	conditionReasonHypervisorTLSNotRequired = "NotRequired"
	conditionReasonCertificatePending       = "CertificatePending"
	conditionReasonCertificateError         = "CertificateError"
	conditionReasonCertificateIssued        = "CertificateIssued"
)

const (
	// vncClientTLSVolumeName and vncClientTLSMountPath place the client certificate
	// of the console proxy in its pods.
	vncClientTLSVolumeName = "vnc-client-tls"
	vncClientTLSMountPath  = "/etc/c5c3/vnc-client-tls"

	// vncCertificateDuration and vncCertificateRenewBefore are the life of a
	// certificate of the VNC connection and the part of it in which cert-manager
	// issues it again. A hypervisor gets a renewed CA certificate only with its own
	// certificate, so it can hold the previous one for the difference of the two.
	// consoleCARenewBefore of the c5c3-operator has to be longer than that.
	vncCertificateDuration    = 2160 * time.Hour
	vncCertificateRenewBefore = 720 * time.Hour

	// maxCommonNameLength is the limit of X.509 for a common name.
	maxCommonNameLength = 64
)

// issuedSecretKeys are the keys a Secret of cert-manager has to hold before one end
// of the VNC connection can use it.
var issuedSecretKeys = []string{corev1.TLSCertKey, corev1.TLSPrivateKeyKey, cmmeta.TLSCAKey}

// vncClientCertificateName names the Certificate of the console proxy and its Secret.
func vncClientCertificateName(nova *novav1alpha1.Nova) string {
	return nova.Name + "-vncproxy-client"
}

// reconcileHypervisorTLS requests the client certificate the console proxy presents to
// the hypervisors, and holds the pipeline until its Secret is complete. The step in
// front of Config is the place to wait: the configuration names the files, and the pods
// that run keep the configuration without them.
//
// A complete Secret lets the pipeline run on, whatever became of the Certificate behind
// it: the pods can mount the files, and the other workloads of the Nova, which do not
// use them, still get their rotated credentials. The condition is False until the
// Certificate is Ready again.
//
// Without an issuer the step deletes the Certificate and its Secret, once no pod of the
// console proxy can mount them any more. The rollout or the deletion of its Deployment
// starts the pass that does it.
func (r *NovaReconciler) reconcileHypervisorTLS(ctx context.Context, children client.Client,
	nova *novav1alpha1.Nova,
) (ctrl.Result, error) {
	report := func(status metav1.ConditionStatus, reason, message string) {
		conditions.SetCondition(&nova.Status.Conditions, metav1.Condition{
			Type:               conditionTypeHypervisorTLSReady,
			Status:             status,
			ObservedGeneration: nova.Generation,
			Reason:             reason,
			Message:            message,
		})
	}
	failed := func(reason string, err error) (ctrl.Result, error) {
		report(metav1.ConditionFalse, reason, err.Error())
		return ctrl.Result{}, err
	}

	served, err := commonmulticluster.ChildrenServeKind(children, r.certManagerAvailable, database.CertificateGVK)
	if err != nil {
		return failed(commonmulticluster.CapabilityProbeFailed,
			fmt.Errorf("probing the target cluster for the Certificate kind: %w", err))
	}
	key := client.ObjectKey{Namespace: nova.Namespace, Name: vncClientCertificateName(nova)}

	issuer := nova.Spec.HypervisorTLSIssuer()
	if issuer == nil {
		if served {
			if err := r.deleteUnusedVNCClientCertificate(ctx, children, nova, key); err != nil {
				return failed(conditionReasonCertificateError, err)
			}
		}
		report(metav1.ConditionTrue, conditionReasonHypervisorTLSNotRequired,
			"The console proxy needs no client certificate: spec.consoleProxy.hypervisorTLS is not set or the proxy is disabled")
		return ctrl.Result{}, nil
	}
	reason, problem := conditionReasonCertificatePending, ""
	if !served {
		reason = conditionReasonCertificateError
		problem = "spec.consoleProxy.hypervisorTLS needs cert-manager, and the cluster of this Nova does not serve the cert-manager.io/v1 Certificate kind"
	} else {
		issued, err := commontls.EnsureCertificate(ctx, children, r.Scheme, nova, vncClientCertificate(nova, key, issuer))
		if err != nil {
			return failed(conditionReasonCertificateError, fmt.Errorf("ensuring the client certificate of the console proxy: %w", err))
		}
		if !issued {
			problem = fmt.Sprintf("Waiting for cert-manager to issue Certificate %s", key)
		}
	}
	_, missing, err := readIssuedSecret(ctx, children, key)
	if err != nil {
		return failed(conditionReasonCertificateError, err)
	}
	if problem = cmp.Or(problem, missing); problem != "" {
		report(metav1.ConditionFalse, reason, problem)
		if missing != "" {
			return ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}, nil
		}
		return ctrl.Result{}, nil
	}
	report(metav1.ConditionTrue, conditionReasonCertificateIssued,
		fmt.Sprintf("The console proxy connects to the hypervisors with the certificate in Secret %s", key))
	return ctrl.Result{}, nil
}

// vncClientCertificate renders the client certificate of the console proxy. Its common
// name is what gives it a subject: QEMU closes the connection of a client whose
// certificate has none.
func vncClientCertificate(nova *novav1alpha1.Nova, key client.ObjectKey, issuer *commonv1.IssuerRefSpec) *certmanagerv1.Certificate {
	cert := vncCertificate(key, commonLabels(nova), issuer, certmanagerv1.UsageClientAuth)
	cert.Spec.CommonName = key.Name[:min(len(key.Name), maxCommonNameLength)]
	return cert
}

// vncCertificate renders what the certificates of both ends of the VNC connection have
// in common. QEMU before 10.2 asks for the usage key encipherment.
func vncCertificate(key client.ObjectKey, labels map[string]string, issuer *commonv1.IssuerRefSpec,
	usage certmanagerv1.KeyUsage,
) *certmanagerv1.Certificate {
	return &certmanagerv1.Certificate{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: labels},
		Spec: certmanagerv1.CertificateSpec{
			SecretName:  key.Name,
			Duration:    &metav1.Duration{Duration: vncCertificateDuration},
			RenewBefore: &metav1.Duration{Duration: vncCertificateRenewBefore},
			PrivateKey:  &certmanagerv1.CertificatePrivateKey{Algorithm: certmanagerv1.ECDSAKeyAlgorithm, Size: 256},
			Usages: []certmanagerv1.KeyUsage{
				usage,
				certmanagerv1.UsageDigitalSignature,
				certmanagerv1.UsageKeyEncipherment,
			},
			IssuerRef: cmmeta.IssuerReference{
				Name:  issuer.Name,
				Kind:  cmp.Or(issuer.Kind, commonv1.ClusterIssuerKind),
				Group: database.CertificateGVK.Group,
			},
		},
	}
}

// deleteUnusedVNCClientCertificate deletes the Certificate key and then the Secret
// cert-manager issued for it. Both stay while a pod of the console proxy can mount the
// Secret: the kubelet starts no pod whose Secret is missing. A Certificate somebody else
// controls stays, and so does its Secret.
func (r *NovaReconciler) deleteUnusedVNCClientCertificate(ctx context.Context, children client.Client,
	nova *novav1alpha1.Nova, key client.ObjectKey,
) error {
	if mounted, err := mountsVNCClientCertificate(ctx, children, nova); err != nil || mounted {
		return err
	}
	kept, err := commontls.DeleteCertificate(ctx, children, r.Scheme, nova, key, "console proxy client Certificate")
	if err != nil || kept {
		return err
	}
	return deleteIssuedSecret(ctx, children, key)
}

// mountsVNCClientCertificate reports whether a pod of the console proxy can mount the
// client certificate: the live Deployment names its volume, or has not rolled out since
// it does not.
func mountsVNCClientCertificate(ctx context.Context, children client.Reader, nova *novav1alpha1.Nova) (bool, error) {
	key := client.ObjectKey{Namespace: nova.Namespace, Name: consoleProxyName(nova)}
	deploy := &appsv1.Deployment{}
	if err := children.Get(ctx, key, deploy); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("getting Deployment %s: %w", key, err)
	}
	return !deployment.RolledOut(deploy) || slices.ContainsFunc(deploy.Spec.Template.Spec.Volumes,
		func(volume corev1.Volume) bool { return volume.Name == vncClientTLSVolumeName }), nil
}

// readIssuedSecret reads the Secret cert-manager issues a Certificate into. missing
// says what the Secret still lacks, and is empty when it holds all of issuedSecretKeys.
func readIssuedSecret(ctx context.Context, c client.Reader, key client.ObjectKey) (secret *corev1.Secret, missing string, err error) {
	secret = &corev1.Secret{}
	if err := c.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Sprintf("Waiting for Secret %s", key), nil
		}
		return nil, "", fmt.Errorf("getting Secret %s: %w", key, err)
	}
	for _, name := range issuedSecretKeys {
		if len(secret.Data[name]) == 0 {
			return nil, fmt.Sprintf("Waiting for key %q in Secret %s", name, key), nil
		}
	}
	return secret, "", nil
}

// deleteIssuedSecret deletes Secret key when cert-manager issued it for the Certificate
// of the same name. cert-manager writes no owner reference on such a Secret, so nothing
// collects it, and marks it with an annotation. A Secret without that mark is somebody
// else's and stays.
func deleteIssuedSecret(ctx context.Context, c client.Client, key client.ObjectKey) error {
	secret := &corev1.Secret{}
	if err := c.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("getting Secret %s: %w", key, err)
	}
	if secret.Annotations[certmanagerv1.CertificateNameKey] != key.Name {
		return nil
	}
	if err := client.IgnoreNotFound(c.Delete(ctx, secret)); err != nil {
		return fmt.Errorf("deleting Secret %s: %w", key, err)
	}
	return nil
}

// vncClientTLSVolumeAndMount returns the volume with the client certificate of the
// console proxy and its mount. The files have mode 0400, and the openstack user reads
// them through the fsGroup of the pod.
func vncClientTLSVolumeAndMount(nova *novav1alpha1.Nova) (corev1.Volume, corev1.VolumeMount) {
	return corev1.Volume{
		Name: vncClientTLSVolumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName:  vncClientCertificateName(nova),
				DefaultMode: ptr.To(int32(0o400)),
			},
		},
	}, corev1.VolumeMount{
		Name: vncClientTLSVolumeName, MountPath: vncClientTLSMountPath, ReadOnly: true,
	}
}
