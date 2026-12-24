// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	esov1alpha1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1alpha1"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	mcruntime "sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// placeAdoption places the adopted Keystone of cp in the namespace identity,
// on the target cluster named cluster, or on the management cluster when
// cluster is empty.
func placeAdoption(cp *c5c3v1alpha1.ControlPlane, lifecycle c5c3v1alpha1.ServiceNamespaceLifecycle, cluster string) {
	cp.Spec.Services.Keystone.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{Name: "identity", Lifecycle: lifecycle}
	if cluster != "" {
		cp.Spec.Services.Keystone.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: cluster}
	}
}

// placedAdoptionEnv is a reconciler with one management cluster and one
// target cluster, and a ControlPlane whose adoption is placed on one of them.
type placedAdoptionEnv struct {
	r        *ControlPlaneReconciler
	cp       *c5c3v1alpha1.ControlPlane
	home     client.Client
	target   client.Client
	resolver *childrenResolver
}

// site returns the client of the cluster the adoption is placed on.
func (e *placedAdoptionEnv) site() client.Client {
	if e.cp.KeystoneTargetClusterRef() != nil {
		return e.target
	}
	return e.home
}

// passes runs n reconcile passes, each of which must succeed.
func (e *placedAdoptionEnv) passes(t *testing.T, n int) time.Duration {
	t.Helper()
	var requeue time.Duration
	for range n {
		requeue = reconcileAdoptionOnce(t, e.r, e.cp)
	}
	return requeue
}

// homeAdminPassword is the copy of the admin password Secret the ControlPlane
// reads in its own namespace.
func homeAdminPassword(cp *c5c3v1alpha1.ControlPlane, password string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: cp.Namespace, Name: cp.Spec.KORC.AdminCredential.PasswordSecretRef.Name},
		Data:       map[string][]byte{"password": []byte(password)},
	}
}

// newPlacedAdoptionEnv returns an environment for cp, which must already carry
// its placement. The home copy of the admin password is present; atSite are the
// objects that exist at the placement.
func newPlacedAdoptionEnv(t *testing.T, cp *c5c3v1alpha1.ControlPlane, atSite ...client.Object) *placedAdoptionEnv {
	t.Helper()
	atHome := []client.Object{homeAdminPassword(cp, "admin-pw")}
	var onTarget []client.Object
	if cp.KeystoneTargetClusterRef() != nil {
		onTarget = atSite
	} else {
		atHome = append(atHome, atSite...)
	}
	r, home := newAdoptionTestReconciler(t, atHome...)
	_, target := newAdoptionTestReconciler(t, onTarget...)
	resolver := &childrenResolver{children: target}
	r.Resolver = resolver
	return &placedAdoptionEnv{r: r, cp: cp, home: home, target: target, resolver: resolver}
}

// placedAdoptionInputs returns every Secret the attach check reads at the
// placement of cp, except those named in without.
func placedAdoptionInputs(cp *c5c3v1alpha1.ControlPlane, without ...string) []client.Object {
	all := append(adoptionInputSecrets(cp),
		adoptionSecret(cp, cp.Spec.KORC.AdminCredential.PasswordSecretRef.Name, map[string]string{"password": "admin-pw"}))
	var objs []client.Object
	for _, o := range all {
		if !slices.Contains(without, o.GetName()) {
			objs = append(objs, o)
		}
	}
	return objs
}

// adoptionClusters names the two clusters an adoption can be placed on, by the
// target cluster its spec declares.
var adoptionClusters = map[string]string{"management cluster": "", "target cluster": "edge"}

// TestReconcileAdoption_PlacedFirstPassRecords pins the pass that records the
// placement: status.adoption.placement carries all three fields, the pass
// requeues, and it creates nothing. The check Jobs of an earlier adoption
// without a placement go in the same pass, and a delete that fails leaves no
// record behind. A cluster that does not resolve is never recorded, so its
// placement can be corrected.
func TestReconcileAdoption_PlacedFirstPassRecords(t *testing.T) {
	for _, tt := range []struct {
		name      string
		lifecycle c5c3v1alpha1.ServiceNamespaceLifecycle
		cluster   string
		want      c5c3v1alpha1.KeystoneAdoptionPlacementStatus
	}{
		{
			name:      "Managed namespace on the management cluster",
			lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
			want:      c5c3v1alpha1.KeystoneAdoptionPlacementStatus{Namespace: "identity", Lifecycle: "Managed"},
		},
		{
			name:    "a lifecycle that bypassed defaulting, on a target cluster",
			cluster: "edge",
			want: c5c3v1alpha1.KeystoneAdoptionPlacementStatus{
				Namespace: "identity", Lifecycle: "Managed", TargetCluster: "edge",
			},
		},
		{
			name:      "External namespace on a target cluster",
			lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleExternal,
			cluster:   "edge",
			want: c5c3v1alpha1.KeystoneAdoptionPlacementStatus{
				Namespace: "identity", Lifecycle: "External", TargetCluster: "edge",
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := adoptionExternalControlPlane()
			placeAdoption(cp, tt.lifecycle, tt.cluster)
			e := newPlacedAdoptionEnv(t, cp, placedAdoptionInputs(cp)...)

			g.Expect(e.passes(t, 1)).To(Equal(adoptionPollInterval))
			g.Expect(cp.Status.Adoption.Placement).To(HaveValue(Equal(tt.want)))
			g.Expect(adoptionCondition(t, cp).Reason).To(Equal(adoptionReasonAttachCheckInProgress))
			for _, c := range []client.Client{e.home, e.target} {
				namespaces, jobs := &corev1.NamespaceList{}, &batchv1.JobList{}
				g.Expect(c.List(t.Context(), namespaces)).To(Succeed())
				g.Expect(namespaces.Items).To(BeEmpty())
				g.Expect(c.List(t.Context(), jobs)).To(Succeed())
				g.Expect(jobs.Items).To(BeEmpty())
			}
		})
	}

	t.Run("a mistyped target cluster", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptionExternalControlPlane()
		placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "egde")
		e := newPlacedAdoptionEnv(t, cp, placedAdoptionInputs(cp)...)
		e.resolver.errNames = map[string]error{"egde": mcruntime.ErrClusterNotFound}

		g.Expect(e.passes(t, 2)).To(Equal(namespaceRequeueAfter))
		g.Expect(adoptionCondition(t, cp).Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
		g.Expect(cp.Status.Adoption).To(BeNil(), "nothing was written at the placement, so there is nothing to release")

		// The adoption is removed and declared again with the right name, the
		// recovery the webhook names.
		cp.Spec.Services.Keystone.TargetClusterRef.Name = "edge"
		cp.Generation++
		e.passes(t, 1)
		g.Expect(cp.Status.Adoption.Placement).To(HaveValue(HaveField("TargetCluster", "edge")))
		e.passes(t, 1)
		g.Expect(adoptionJobExists(t, e.target, cp, attachDBCheckJobName(cp))).To(BeTrue())
	})

	t.Run("after an adoption without a placement", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptionExternalControlPlane()
		r, c := newAdoptionTestReconciler(t, adoptionInputSecrets(cp)...)
		reconcileAdoptionOnce(t, r, cp)
		unplaced := cp.DeepCopy()
		g.Expect(adoptionJobExists(t, c, unplaced, attachDBCheckJobName(cp))).To(BeTrue())
		placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "")

		r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return apierrors.NewForbidden(batchv1.Resource("jobs"), "check", errors.New("denied"))
			},
		})
		_, err := r.reconcileAdoption(t.Context(), cp)
		g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "got %v", err)
		g.Expect(cp.Status.Adoption.Placement).To(BeNil(), "the record waits for the cleanup")

		r.Client = c
		reconcileAdoptionOnce(t, r, cp)
		g.Expect(cp.Status.Adoption.Placement).NotTo(BeNil())
		g.Expect(adoptionJobExists(t, c, unplaced, attachDBCheckJobName(cp))).To(BeFalse())
		g.Expect(adoptionJobExists(t, c, unplaced, attachCacheCheckJobName(cp))).To(BeFalse())
	})
}

// TestReconcileAdoption_PlacedNamespace pins how the attach check treats the
// namespace of the placement: it creates a Managed one on every cluster it has
// to exist on, and reports one it cannot use on AdoptionReady alone, without a
// write.
func TestReconcileAdoption_PlacedNamespace(t *testing.T) {
	t.Run("Managed is created on both clusters", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptionExternalControlPlane()
		placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "edge")
		e := newPlacedAdoptionEnv(t, cp)

		e.passes(t, 2)
		home := &corev1.Namespace{}
		g.Expect(e.home.Get(t.Context(), types.NamespacedName{Name: "identity"}, home)).To(Succeed())
		g.Expect(isControlPlaneChild(home, cp)).To(BeTrue())
		onTarget := &corev1.Namespace{}
		g.Expect(e.target.Get(t.Context(), types.NamespacedName{Name: "identity"}, onTarget)).To(Succeed())
		g.Expect(onTarget.Labels).To(Equal(mergedLabels(remoteChildLabels(cp),
			map[string]string{managedByLabel: managedByValue})))
		g.Expect(onTarget.Annotations).To(HaveKeyWithValue(controlPlaneUIDAnnotation, "cp-uid"))
		g.Expect(adoptionCondition(t, cp).Reason).To(Equal(adoptionReasonAttachInputsMissing),
			"the namespace exists before the check asks for the Secrets in it")
	})

	for _, tt := range []struct {
		name      string
		lifecycle c5c3v1alpha1.ServiceNamespaceLifecycle
		cluster   string
		atSite    []client.Object
		resolve   error
		want      string
	}{
		{
			name:      "External and missing",
			lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleExternal,
			want:      "NamespaceNotFound",
		},
		{
			name:      "Managed and created by somebody else",
			lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
			atSite:    []client.Object{existingNamespace("identity", map[string]string{"team": "storage"})},
			want:      "NamespaceNotOwned",
		},
		{
			name:      "on a cluster that does not resolve",
			lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
			cluster:   "edge",
			resolve:   mcruntime.ErrClusterNotFound,
			want:      commonmulticluster.TargetClusterUnavailable,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := adoptionExternalControlPlane()
			placeAdoption(cp, tt.lifecycle, tt.cluster)
			e := newPlacedAdoptionEnv(t, cp, append(placedAdoptionInputs(cp), tt.atSite...)...)
			e.resolver.err = tt.resolve
			for _, condType := range []string{conditionTypeNamespacesReady, conditionTypeKORCReady, conditionTypeCatalogReady} {
				conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
					Type: condType, Status: metav1.ConditionTrue, Reason: "Converged", ObservedGeneration: cp.Generation,
				})
			}

			g.Expect(e.passes(t, 2)).To(Equal(namespaceRequeueAfter))
			cond := adoptionCondition(t, cp)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(tt.want))
			for _, condType := range []string{conditionTypeNamespacesReady, conditionTypeKORCReady, conditionTypeCatalogReady} {
				g.Expect(conditions.GetCondition(cp.Status.Conditions, condType).Reason).To(Equal("Converged"))
			}
			for _, c := range []client.Client{e.home, e.target} {
				jobs, namespaces := &batchv1.JobList{}, &corev1.NamespaceList{}
				g.Expect(c.List(t.Context(), jobs)).To(Succeed())
				g.Expect(jobs.Items).To(BeEmpty())
				g.Expect(c.List(t.Context(), namespaces)).To(Succeed())
				for _, ns := range namespaces.Items {
					g.Expect(ns.Labels).To(Equal(map[string]string{"team": "storage"}), "a foreign namespace stays as it is")
				}
			}
		})
	}
}

// mergedLabels returns the union of the given label sets.
func mergedLabels(sets ...map[string]string) map[string]string {
	merged := map[string]string{}
	for _, set := range sets {
		maps.Copy(merged, set)
	}
	return merged
}

// TestReconcileAdoption_PlacedInputs pins that every input is read at the
// placement: a Secret of the same name in the ControlPlane's namespace does not
// satisfy the check, and the two copies of the admin password must hold the
// same value. No message carries a password.
func TestReconcileAdoption_PlacedInputs(t *testing.T) {
	for _, tt := range []struct {
		name    string
		without string
		replace map[string]string
		noHome  bool
		want    []string
	}{
		{
			name:    "Fernet import Secret only at home",
			without: "kolla-fernet-keys",
			want:    []string{`Fernet import Secret identity/kolla-fernet-keys on target cluster "edge"`, "does not exist"},
		},
		{
			name:    "Fernet import Secret without a key",
			without: "kolla-fernet-keys",
			replace: map[string]string{},
			want:    []string{`Fernet import Secret identity/kolla-fernet-keys on target cluster "edge"`, "holds no key"},
		},
		{
			name:    "credential import Secret only at home",
			without: "kolla-credential-keys",
			want:    []string{`credential import Secret identity/kolla-credential-keys on target cluster "edge"`, "does not exist"},
		},
		{
			name:    "admin password Secret only at home",
			without: "keystone-admin",
			want: []string{
				`admin password Secret identity/keystone-admin on target cluster "edge"`, "does not exist or lacks the key",
				"copy of Secret default/keystone-admin",
			},
		},
		{
			name:    "admin password Secret without its key",
			without: "keystone-admin",
			replace: map[string]string{"pw": "admin-pw"},
			want: []string{
				`admin password Secret identity/keystone-admin on target cluster "edge"`, `lacks the key "password"`,
				"copy of Secret default/keystone-admin",
			},
		},
		{
			name:    "admin password that differs from the copy at home",
			without: "keystone-admin",
			replace: map[string]string{"password": "other-pw"},
			want: []string{
				`Secret identity/keystone-admin on target cluster "edge" and Secret default/keystone-admin`,
				"hold different values",
			},
		},
		{
			name:   "admin password Secret missing at home",
			noHome: true,
			want: []string{
				"admin password Secret default/keystone-admin", "does not exist or lacks the key",
				`Secret identity/keystone-admin on target cluster "edge" cannot be compared`,
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := adoptionExternalControlPlane()
			unplaced := cp.DeepCopy()
			placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "edge")
			atSite := placedAdoptionInputs(cp)
			if tt.without != "" {
				atSite = placedAdoptionInputs(cp, tt.without)
			}
			if tt.replace != nil {
				atSite = append(atSite, adoptionSecret(cp, tt.without, tt.replace))
			}
			e := newPlacedAdoptionEnv(t, cp, atSite...)
			for _, decoy := range adoptionInputSecrets(unplaced) {
				g.Expect(e.home.Create(t.Context(), decoy)).To(Succeed())
			}
			if tt.noHome {
				g.Expect(e.home.Delete(t.Context(), homeAdminPassword(cp, ""))).To(Succeed())
			}

			g.Expect(e.passes(t, 2)).To(Equal(adoptionPollInterval))
			cond := adoptionCondition(t, cp)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(adoptionReasonAttachInputsMissing))
			for _, sub := range tt.want {
				g.Expect(cond.Message).To(ContainSubstring(sub))
			}
			g.Expect(cond.Message).NotTo(Or(ContainSubstring("admin-pw"), ContainSubstring("other-pw")))
			g.Expect(adoptionJobExists(t, e.target, cp, attachDBCheckJobName(cp))).To(BeFalse())
		})
	}
}

// forbidSecret returns c with every read of the object name refused, the answer
// of a target cluster whose access grants do not cover it.
func forbidSecret(c client.Client, name string) client.Client {
	return interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == name {
				return apierrors.NewForbidden(corev1.Resource("secrets"), key.Name, errors.New("denied"))
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
}

// TestReconcileAdoption_PlacedInputReadError pins that a read the target
// cluster refuses is an error naming the Secret, and that AdoptionReady keeps
// what it reported before.
func TestReconcileAdoption_PlacedInputReadError(t *testing.T) {
	for secret, want := range map[string]string{
		"kolla-fernet-keys":     "reading Fernet import Secret identity/kolla-fernet-keys: ",
		"kolla-credential-keys": "reading credential import Secret identity/kolla-credential-keys: ",
		"keystone-admin":        "reading admin password Secret identity/keystone-admin: ",
	} {
		t.Run(secret, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := adoptionExternalControlPlane()
			placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "edge")
			e := newPlacedAdoptionEnv(t, cp, placedAdoptionInputs(cp)...)
			e.passes(t, 2)
			before := *adoptionCondition(t, cp)
			g.Expect(before.Reason).To(Equal(adoptionReasonAttachCheckInProgress))

			e.resolver.children = forbidSecret(e.target, secret)
			_, err := e.r.reconcileAdoption(t.Context(), cp)
			g.Expect(err).To(MatchError(HavePrefix(want)))
			g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "the cause stays in the chain")
			g.Expect(*adoptionCondition(t, cp)).To(Equal(before))
		})
	}
}

// TestReconcileAdoption_PlacedDatabaseSecret pins step 2 at the placement: a
// missing database Secret writes no derived Secret, and a Secret of the derived
// name that somebody else created keeps its data.
func TestReconcileAdoption_PlacedDatabaseSecret(t *testing.T) {
	derivedKey := func(cp *c5c3v1alpha1.ControlPlane) types.NamespacedName {
		return types.NamespacedName{Namespace: "identity", Name: database.ConnectionSecretName(attachInstanceName(cp))}
	}
	for name, cluster := range adoptionClusters {
		t.Run("missing on the "+name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := adoptionExternalControlPlane()
			placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, cluster)
			e := newPlacedAdoptionEnv(t, cp, placedAdoptionInputs(cp, "kolla-database")...)

			g.Expect(e.passes(t, 2)).To(Equal(adoptionPollInterval))
			g.Expect(adoptionCondition(t, cp).Reason).To(Equal(database.ReasonWaitingForDBCredentials))
			g.Expect(apierrors.IsNotFound(e.site().Get(t.Context(), derivedKey(cp), &corev1.Secret{}))).To(BeTrue())
		})

		t.Run("derived Secret of somebody else on the "+name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := adoptionExternalControlPlane()
			placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, cluster)
			foreign := adoptionSecret(cp, derivedKey(cp).Name, map[string]string{"connection": "theirs"})
			e := newPlacedAdoptionEnv(t, cp, append(placedAdoptionInputs(cp), foreign)...)

			g.Expect(e.passes(t, 2)).To(Equal(adoptionPollInterval))
			cond := adoptionCondition(t, cp)
			g.Expect(cond.Reason).To(Equal(adoptionReasonAttachCheckFailed))
			g.Expect(cond.Message).To(ContainSubstring("Secret " + derivedKey(cp).String()))
			g.Expect(cond.Message).To(ContainSubstring("was not created by this ControlPlane"))
			live := &corev1.Secret{}
			g.Expect(e.site().Get(t.Context(), derivedKey(cp), live)).To(Succeed())
			g.Expect(live.Data).To(HaveKeyWithValue("connection", []byte("theirs")))
			g.Expect(adoptionJobExists(t, e.site(), cp, attachDBCheckJobName(cp))).To(BeFalse())
		})
	}
}

// TestReconcileAdoption_PlacedCheckJobs pins steps 3 and 4 at the placement:
// both Jobs and the derived Secret land in the Keystone namespace on its
// cluster under the marks that cluster permits, a failed Job is reported with
// its location, a Job somebody else created is refused, and two completed Jobs
// validate the attach.
func TestReconcileAdoption_PlacedCheckJobs(t *testing.T) {
	for name, cluster := range adoptionClusters {
		newEnv := func(t *testing.T, extra ...client.Object) *placedAdoptionEnv {
			cp := adoptionExternalControlPlane()
			placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, cluster)
			return newPlacedAdoptionEnv(t, cp, append(placedAdoptionInputs(cp), extra...)...)
		}

		t.Run("created and validated on the "+name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			e := newEnv(t)
			e.passes(t, 2)
			g.Expect(adoptionCondition(t, e.cp).Reason).To(Equal(adoptionReasonAttachCheckInProgress))

			marks := controlPlaneChildLabels(e.cp)
			if cluster != "" {
				marks = remoteChildLabels(e.cp)
			}
			derived := &corev1.Secret{}
			g.Expect(e.site().Get(t.Context(), types.NamespacedName{
				Namespace: "identity", Name: database.ConnectionSecretName(attachInstanceName(e.cp)),
			}, derived)).To(Succeed())
			g.Expect(derived.Labels).To(Equal(marks))
			g.Expect(derived.OwnerReferences).To(BeEmpty())
			for _, jobName := range []string{attachDBCheckJobName(e.cp), attachCacheCheckJobName(e.cp)} {
				j := getAdoptionJob(t, e.site(), e.cp, jobName)
				g.Expect(j.Labels).To(Equal(mergedLabels(marks, map[string]string{adoptionCheckLabel: "true"})))
				g.Expect(j.OwnerReferences).To(BeEmpty(), "an owner reference cannot cross a namespace")
				markAdoptionJob(t, e.site(), e.cp, jobName, batchv1.JobComplete, time.Now())
			}
			if cluster != "" {
				homeJobs := &batchv1.JobList{}
				g.Expect(e.home.List(t.Context(), homeJobs)).To(Succeed())
				g.Expect(homeJobs.Items).To(BeEmpty())
			}

			g.Expect(e.passes(t, 1)).To(BeZero())
			cond := adoptionCondition(t, e.cp)
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(cond.Reason).To(Equal(c5c3v1alpha1.AdoptionReasonAttachValidated))
			g.Expect(e.cp.Status.Adoption.Placement).NotTo(BeNil(), "the record stays with the adoption")
		})

		t.Run("failed on the "+name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			e := newEnv(t)
			e.passes(t, 2)
			failed := attachDBCheckJobName(e.cp)
			markAdoptionJob(t, e.site(), e.cp, failed, batchv1.JobFailed, time.Now())

			e.passes(t, 1)
			cond := adoptionCondition(t, e.cp)
			g.Expect(cond.Reason).To(Equal(adoptionReasonAttachCheckFailed))
			want := "Job " + failed + " failed; inspect it with kubectl logs -n identity job/" + failed
			if cluster != "" {
				want += ` on target cluster "edge"`
			}
			g.Expect(cond.Message).To(Equal(want))

			markAdoptionJob(t, e.site(), e.cp, failed, batchv1.JobFailed, time.Now().Add(-attachCheckRetryDelay))
			e.passes(t, 1)
			g.Expect(adoptionJobExists(t, e.site(), e.cp, failed)).To(BeFalse(), "the retry deletes the Job where it ran")
		})

		for _, labels := range []map[string]string{nil, {adoptionCheckLabel: "true"}} {
			t.Run("a Job of somebody else on the "+name, func(t *testing.T) {
				g := NewGomegaWithT(t)
				e := newEnv(t, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
					Namespace: "identity", Name: "cp-keystone-attach-db-check", UID: "theirs", Labels: labels,
				}})
				e.passes(t, 1)

				_, err := e.r.reconcileAdoption(t.Context(), e.cp)
				g.Expect(err).To(MatchError(ContainSubstring("refusing to adopt pre-existing Job identity/cp-keystone-attach-db-check")))
				g.Expect(string(getAdoptionJob(t, e.site(), e.cp, attachDBCheckJobName(e.cp)).UID)).To(Equal("theirs"))
			})
		}
	}

	// The label-filtered cache does not hold a Job without the check label, so
	// the refusal rests on the read of the target cluster's API server.
	t.Run("a Job the target's cache does not hold", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptionExternalControlPlane()
		placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "edge")
		foreign := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Namespace: "identity", Name: attachDBCheckJobName(cp), UID: "theirs",
		}}
		filtered, live := newLabelFilteredAdoptionReconciler(t, append(placedAdoptionInputs(cp), foreign)...)
		r, _ := newAdoptionTestReconciler(t, homeAdminPassword(cp, "admin-pw"))
		r.Resolver = &childrenResolver{children: filtered.Client, reader: live}
		reconcileAdoptionOnce(t, r, cp)

		_, err := r.reconcileAdoption(t.Context(), cp)
		g.Expect(err).To(MatchError(ContainSubstring("refusing to adopt pre-existing Job identity/cp-keystone-attach-db-check")))
		g.Expect(adoptionJobExists(t, live, cp, foreign.Name)).To(BeTrue())
	})

	t.Run("its own Job without the check label on the target cluster", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptionExternalControlPlane()
		placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "edge")
		unlabelled := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Namespace: "identity", Name: attachDBCheckJobName(cp), Labels: remoteChildLabels(cp),
		}}
		filtered, live := newLabelFilteredAdoptionReconciler(t, append(placedAdoptionInputs(cp), unlabelled)...)
		r, _ := newAdoptionTestReconciler(t, homeAdminPassword(cp, "admin-pw"))
		r.Resolver = &childrenResolver{children: filtered.Client, reader: live}
		reconcileAdoptionOnce(t, r, cp)

		reconcileAdoptionOnce(t, r, cp)
		g.Expect(adoptionJobExists(t, live, cp, unlabelled.Name)).To(BeFalse(), "the unlabelled Job is deleted on the target")
		reconcileAdoptionOnce(t, r, cp)
		g.Expect(getAdoptionJob(t, live, cp, unlabelled.Name).Labels).To(HaveKeyWithValue(adoptionCheckLabel, "true"))
	})
}

// placedManagedEnv returns an environment for build's ControlPlane, in Managed
// mode with its Keystone placed on cluster. rotation is the state of the
// Keystone child, which stays on the management cluster.
func placedManagedEnv(t *testing.T, cp *c5c3v1alpha1.ControlPlane, cluster string,
	rotation keystonev1alpha1.AdoptionKeyRotation, atSite ...client.Object,
) *placedAdoptionEnv {
	t.Helper()
	placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, cluster)
	e := newPlacedAdoptionEnv(t, cp, atSite...)
	if err := e.home.Create(t.Context(), adoptedKeystoneChild(cp, rotation)); err != nil {
		t.Fatalf("creating the Keystone child: %v", err)
	}
	return e
}

// TestReconcileAdoption_PlacedStopCheck pins the stop check at the placement:
// the Job runs in the Keystone namespace on its cluster, a failure names both,
// and the release deletes the Job there.
func TestReconcileAdoption_PlacedStopCheck(t *testing.T) {
	for name, cluster := range adoptionClusters {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := releasingControlPlane()
			e := placedManagedEnv(t, cp, cluster, keystonev1alpha1.AdoptionKeyRotationPaused)

			g.Expect(e.passes(t, 1)).To(Equal(adoptionPollInterval))
			stopCheck := getAdoptionJob(t, e.site(), cp, stopCheckJobName(cp))
			g.Expect(isControlPlaneChild(stopCheck, cp)).To(BeTrue())
			g.Expect(stopCheck.OwnerReferences).To(BeEmpty())

			markAdoptionJob(t, e.site(), cp, stopCheckJobName(cp), batchv1.JobFailed, time.Now())
			e.passes(t, 1)
			cond := adoptionCondition(t, cp)
			g.Expect(cond.Reason).To(Equal(adoptionReasonWaitingToStop))
			g.Expect(cond.Message).To(ContainSubstring("kubectl logs -n identity job/cp-keystone-stop-check"))
			if cluster != "" {
				g.Expect(cond.Message).To(ContainSubstring(`on target cluster "edge"`))
			}

			child := &keystonev1alpha1.Keystone{}
			g.Expect(e.home.Get(t.Context(), types.NamespacedName{Namespace: "identity", Name: keystoneName(cp)}, child)).To(Succeed())
			child.Spec.Adoption.KeyRotation = keystonev1alpha1.AdoptionKeyRotationReleased
			g.Expect(e.home.Update(t.Context(), child)).To(Succeed())
			cp.Status.Adoption.AdminPasswordInOpenBao = true
			g.Expect(e.passes(t, 1)).To(BeZero())
			g.Expect(adoptionJobExists(t, e.site(), cp, stopCheckJobName(cp))).To(BeFalse())
		})
	}
}

// TestReconcileAdoption_PlacedAdminPasswordTakeover pins the takeover at the
// placement: it reads and writes in the Keystone namespace on its cluster, it
// pushes nothing while the user's Secret is unusable there or differs from the
// copy the ControlPlane reads, it deletes the PushSecret once the value is back,
// and an ExternalSecret somebody else created there does not finish it.
func TestReconcileAdoption_PlacedAdminPasswordTakeover(t *testing.T) {
	for name, cluster := range adoptionClusters {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := takeoverControlPlane()
			e := placedManagedEnv(t, cp, cluster, keystonev1alpha1.AdoptionKeyRotationReleased)

			waiting := func(subs ...string) {
				t.Helper()
				g.Expect(e.passes(t, 1)).To(Equal(adoptionPollInterval))
				cond := adoptionCondition(t, cp)
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(adoptionReasonTakeoverInProgress))
				for _, sub := range subs {
					g.Expect(cond.Message).To(ContainSubstring(sub))
				}
				g.Expect(cond.Message).NotTo(Or(ContainSubstring("admin-pw"), ContainSubstring("other-pw")))
			}
			waiting("Secret identity/keystone-admin", "does not exist or lacks the key")
			g.Expect(pushSecretExists(t, e.site(), cp)).To(BeFalse())

			userSecret := adoptionSecret(cp, "keystone-admin", map[string]string{"password": "other-pw"})
			g.Expect(e.site().Create(t.Context(), userSecret)).To(Succeed())
			waiting("identity/keystone-admin", "default/keystone-admin", "hold different values")
			g.Expect(pushSecretExists(t, e.site(), cp)).To(BeFalse(), "a stale copy is never pushed")

			userSecret.Data["password"] = []byte("admin-pw")
			g.Expect(e.site().Update(t.Context(), userSecret)).To(Succeed())
			waiting("pushes the admin password to OpenBao at bootstrap/identity/cp-keystone/admin")
			ps := &esov1alpha1.PushSecret{}
			g.Expect(e.site().Get(t.Context(), types.NamespacedName{
				Namespace: "identity", Name: adminTakeoverPushSecretName(cp),
			}, ps)).To(Succeed())
			g.Expect(isControlPlaneChild(ps, cp)).To(BeTrue())
			g.Expect(ps.OwnerReferences).To(BeEmpty())
			g.Expect(ps.Spec.Selector.Secret.Name).To(Equal("keystone-admin"))

			setPushSecretReady(t, e.site(), cp, corev1.ConditionTrue, "PushSecret synced")
			waiting("waiting for ExternalSecret cp-keystone-admin-credentials")
			es := &esov1.ExternalSecret{}
			g.Expect(e.site().Get(t.Context(), types.NamespacedName{
				Namespace: "identity", Name: adminPasswordSecretName(cp),
			}, es)).To(Succeed())
			es.Status.Conditions = []esov1.ExternalSecretStatusCondition{{Type: esov1.ExternalSecretReady, Status: corev1.ConditionTrue}}
			g.Expect(e.site().Status().Update(t.Context(), es)).To(Succeed())
			waiting("to hold the password of Secret keystone-admin")

			g.Expect(e.site().Create(t.Context(),
				adoptionSecret(cp, adminPasswordSecretName(cp), map[string]string{"password": "admin-pw"}))).To(Succeed())
			g.Expect(e.passes(t, 1)).To(Equal(adoptionPollInterval),
				"the pass that sets the flag asks for the one that moves the child to the operator's Secret")
			g.Expect(cp.Status.Adoption.AdminPasswordInOpenBao).To(BeTrue())
			g.Expect(pushSecretExists(t, e.site(), cp)).To(BeFalse())
		})
	}

	for name, cluster := range adoptionClusters {
		t.Run("a Ready ExternalSecret of somebody else on the "+name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := takeoverControlPlane()
			e := placedManagedEnv(t, cp, cluster, keystonev1alpha1.AdoptionKeyRotationReleased)
			g.Expect(e.site().Create(t.Context(),
				adoptionSecret(cp, "keystone-admin", map[string]string{"password": "admin-pw"}))).To(Succeed())
			foreign := adminPasswordExternalSecret(cp)
			g.Expect(e.site().Create(t.Context(), foreign)).To(Succeed())
			foreign.Status.Conditions = []esov1.ExternalSecretStatusCondition{{Type: esov1.ExternalSecretReady, Status: corev1.ConditionTrue}}
			g.Expect(e.site().Status().Update(t.Context(), foreign)).To(Succeed())

			g.Expect(e.passes(t, 1)).To(Equal(adoptionPollInterval))
			cond := adoptionCondition(t, cp)
			g.Expect(cond.Reason).To(Equal(adoptionReasonTakeoverInProgress))
			g.Expect(cond.Message).To(ContainSubstring("ExternalSecret identity/cp-keystone-admin-credentials"))
			g.Expect(cond.Message).To(ContainSubstring("was not created by this ControlPlane"))
			g.Expect(cp.Status.Adoption.AdminPasswordInOpenBao).To(BeFalse())
			expectPresent(t, e.site(), foreign)

			g.Expect(e.site().Delete(t.Context(), foreign)).To(Succeed())
			e.passes(t, 1)
			g.Expect(pushSecretExists(t, e.site(), cp)).To(BeTrue(), "the takeover goes on once the name is free")
		})
	}

	t.Run("a read the target cluster refuses", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := takeoverControlPlane()
		e := placedManagedEnv(t, cp, "edge", keystonev1alpha1.AdoptionKeyRotationReleased)
		e.resolver.children = forbidSecret(e.target, "keystone-admin")

		_, err := e.r.reconcileAdoption(t.Context(), cp)
		g.Expect(err).To(MatchError(HavePrefix("reading admin password Secret identity/keystone-admin: ")))
		g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "the cause stays in the chain")
		g.Expect(pushSecretExists(t, e.target, cp)).To(BeFalse())
	})
}

// TestReconcileAdoption_PlacedManagedUnresolvedCluster pins a target cluster
// that does not resolve after the switch: AdoptionReady names the reason, and
// the pass writes nothing.
func TestReconcileAdoption_PlacedManagedUnresolvedCluster(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := releasingControlPlane()
	e := placedManagedEnv(t, cp, "edge", keystonev1alpha1.AdoptionKeyRotationPaused)
	e.resolver.err = mcruntime.ErrClusterNotFound

	g.Expect(e.passes(t, 1)).To(Equal(namespaceRequeueAfter))
	cond := adoptionCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	g.Expect(cond.Message).To(ContainSubstring("cluster not found"))
	for _, c := range []client.Client{e.home, e.target} {
		g.Expect(adoptionJobExists(t, c, cp, stopCheckJobName(cp))).To(BeFalse())
	}
}

// TestReconcileAdoption_PlacedManagedWritesTheRecordBack pins the recovery of a
// cleared status.adoption: the placement comes back from the spec in the same
// pass that runs the stop check, also while the cluster does not resolve, and an
// adoption without a placement gets no record.
func TestReconcileAdoption_PlacedManagedWritesTheRecordBack(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := releasingControlPlane()
	e := placedManagedEnv(t, cp, "edge", keystonev1alpha1.AdoptionKeyRotationPaused)
	want := c5c3v1alpha1.KeystoneAdoptionPlacementStatus{Namespace: "identity", Lifecycle: "Managed", TargetCluster: "edge"}

	e.resolver.err = mcruntime.ErrClusterNotFound
	e.passes(t, 1)
	g.Expect(cp.Status.Adoption.Placement).To(HaveValue(Equal(want)))

	cp.Status.Adoption = nil
	e.resolver.err = nil
	e.passes(t, 1)
	g.Expect(cp.Status.Adoption.Placement).To(HaveValue(Equal(want)))
	g.Expect(adoptionJobExists(t, e.target, cp, stopCheckJobName(cp))).To(BeTrue(), "the record does not hold the pass")

	unplaced := releasingControlPlane()
	r, _ := newAdoptionTestReconciler(t, adoptedKeystoneChild(unplaced, keystonev1alpha1.AdoptionKeyRotationPaused))
	reconcileAdoptionOnce(t, r, unplaced)
	g.Expect(unplaced.Status.Adoption.Placement).To(BeNil())
}

// undeclareAdoption removes the adoption, its infrastructure and the placement
// the way the one update the webhook admits does.
func undeclareAdoption(cp *c5c3v1alpha1.ControlPlane) {
	cp.Spec.Services.Keystone.Adoption = nil
	cp.Spec.Services.Keystone.Namespace = nil
	cp.Spec.Services.Keystone.TargetClusterRef = nil
	cp.Spec.Infrastructure = nil
	cp.Generation++
}

// placedArtifacts returns every object adoptionArtifacts names, in namespace
// identity, labelled as cp's children the way a placed adoption writes them.
func placedArtifacts(cp *c5c3v1alpha1.ControlPlane) []client.Object {
	objs := adoptionArtifacts(cp, "identity")
	for _, obj := range objs {
		obj.SetLabels(mergedLabels(remoteChildLabels(cp), controlPlaneChildLabels(cp)))
	}
	return objs
}

// placedNamespaceObject returns the Managed namespace identity as the attach
// check creates it, once per cluster.
func placedNamespaceObject(cp *c5c3v1alpha1.ControlPlane) *corev1.Namespace {
	ns := placedNamespaceOnTarget(cp, "identity")
	ns.Labels = mergedLabels(remoteChildLabels(cp), controlPlaneChildLabels(cp))
	return ns
}

// TestReconcileAdoption_ReleasesThePlacement pins what happens to a recorded
// placement the spec no longer declares: every object of the adoption goes, a
// Managed namespace goes on each cluster it was created on, and only then is the
// record cleared. The user's Secrets and an object of the same name that is not
// the ControlPlane's stay.
func TestReconcileAdoption_ReleasesThePlacement(t *testing.T) {
	for clusterName, cluster := range adoptionClusters {
		for _, lifecycle := range []c5c3v1alpha1.ServiceNamespaceLifecycle{
			c5c3v1alpha1.ServiceNamespaceLifecycleManaged, c5c3v1alpha1.ServiceNamespaceLifecycleExternal,
		} {
			t.Run(string(lifecycle)+" namespace on the "+clusterName, func(t *testing.T) {
				g := NewGomegaWithT(t)
				cp := adoptionExternalControlPlane()
				placeAdoption(cp, lifecycle, cluster)
				inputs := placedAdoptionInputs(cp)
				foreign := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "identity", Name: stopCheckJobName(cp)}}
				artifacts := slices.DeleteFunc(placedArtifacts(cp), func(o client.Object) bool {
					return o.GetName() == foreign.Name
				})
				e := newPlacedAdoptionEnv(t, cp, slices.Concat(inputs, artifacts, []client.Object{foreign, placedNamespaceObject(cp)})...)
				if cluster != "" {
					g.Expect(e.home.Create(t.Context(), placedNamespaceObject(cp))).To(Succeed())
				}
				e.passes(t, 1)
				g.Expect(cp.Status.Adoption.Placement).NotTo(BeNil())

				undeclareAdoption(cp)
				g.Expect(e.passes(t, 1)).To(BeZero())
				g.Expect(adoptionCondition(t, cp).Reason).To(Equal(adoptionReasonNotAdopting))
				g.Expect(cp.Status.Adoption).To(BeNil())
				site := e.home
				if cluster != "" {
					site = e.target
				}
				expectSwept(t, site, artifacts...)
				expectPresent(t, site, append(inputs, foreign)...)
				check := expectSwept
				if lifecycle == c5c3v1alpha1.ServiceNamespaceLifecycleExternal {
					check = expectPresent
				}
				check(t, site, placedNamespaceObject(cp))
				check(t, e.home, placedNamespaceObject(cp))
			})
		}
	}

	t.Run("a cluster that does not resolve keeps the record", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptionExternalControlPlane()
		placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "edge")
		e := newPlacedAdoptionEnv(t, cp, append(placedArtifacts(cp), placedNamespaceObject(cp))...)
		g.Expect(e.home.Create(t.Context(), placedNamespaceObject(cp))).To(Succeed())
		e.passes(t, 1)
		recorded := *cp.Status.Adoption.Placement
		undeclareAdoption(cp)
		e.resolver.err = mcruntime.ErrClusterNotFound

		g.Expect(e.passes(t, 2)).To(Equal(namespaceRequeueAfter))
		cond := adoptionCondition(t, cp)
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
		g.Expect(cond.Message).To(ContainSubstring("cluster not found"))
		g.Expect(cp.Status.Adoption.Placement).To(HaveValue(Equal(recorded)))
		expectPresent(t, e.target, placedArtifacts(cp)...)
		expectPresent(t, e.home, placedNamespaceObject(cp))

		e.resolver.err = nil
		e.passes(t, 1)
		g.Expect(cp.Status.Adoption).To(BeNil())
		expectSwept(t, e.target, append(placedArtifacts(cp), placedNamespaceObject(cp))...)
		expectSwept(t, e.home, placedNamespaceObject(cp))
	})

	t.Run("a forbidden Job delete on the management cluster keeps the record", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptionExternalControlPlane()
		placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "")
		e := newPlacedAdoptionEnv(t, cp, append(placedArtifacts(cp), placedNamespaceObject(cp))...)
		e.passes(t, 1)
		undeclareAdoption(cp)
		var policies []metav1.DeletionPropagation
		denied := true
		e.r.Client = interceptor.NewClient(e.home.(client.WithWatch), interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, isJob := obj.(*batchv1.Job); isJob {
					policies = append(policies, ptr.Deref((&client.DeleteOptions{}).ApplyOptions(opts).PropagationPolicy, ""))
					if denied {
						return apierrors.NewForbidden(batchv1.Resource("jobs"), obj.GetName(), errors.New("denied"))
					}
				}
				return c.Delete(ctx, obj, opts...)
			},
		})

		_, err := e.r.reconcileAdoption(t.Context(), cp)
		g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "got %v", err)
		g.Expect(err).To(MatchError(ContainSubstring("deleting *v1.Job identity/cp-keystone-attach-db-check of a released adoption: ")))
		g.Expect(cp.Status.Adoption.Placement).NotTo(BeNil())
		expectPresent(t, e.home, placedNamespaceObject(cp))

		denied = false
		e.passes(t, 1)
		g.Expect(cp.Status.Adoption).To(BeNil())
		expectSwept(t, e.home, append(placedArtifacts(cp), placedNamespaceObject(cp))...)
		g.Expect(policies).To(HaveEach(metav1.DeletePropagationBackground))
		g.Expect(e.resolver.names).To(BeEmpty(), "a record without targetCluster resolves no cluster")
	})

	t.Run("a read that fails keeps the record", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptionExternalControlPlane()
		placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "edge")
		e := newPlacedAdoptionEnv(t, cp, append(placedArtifacts(cp), placedNamespaceObject(cp))...)
		e.passes(t, 1)
		undeclareAdoption(cp)
		name := database.ConnectionSecretName(attachInstanceName(cp))
		e.resolver.reader = forbidSecret(e.target, name)

		_, err := e.r.reconcileAdoption(t.Context(), cp)
		g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "got %v", err)
		g.Expect(err).To(MatchError(ContainSubstring("reading *v1.Secret identity/" + name + " of a released adoption: ")))
		g.Expect(cp.Status.Adoption.Placement).NotTo(BeNil())
		expectPresent(t, e.target, placedNamespaceObject(cp))
	})

	t.Run("a forbidden namespace delete on the target cluster keeps the record", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptionExternalControlPlane()
		placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "edge")
		e := newPlacedAdoptionEnv(t, cp, append(placedArtifacts(cp), placedNamespaceObject(cp))...)
		e.passes(t, 1)
		undeclareAdoption(cp)
		e.resolver.children = interceptor.NewClient(e.target.(client.WithWatch), interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, isNamespace := obj.(*corev1.Namespace); isNamespace {
					return apierrors.NewForbidden(corev1.Resource("namespaces"), obj.GetName(), errors.New("denied"))
				}
				return c.Delete(ctx, obj, opts...)
			},
		})

		_, err := e.r.reconcileAdoption(t.Context(), cp)
		g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "got %v", err)
		g.Expect(cp.Status.Adoption.Placement).NotTo(BeNil())
		expectPresent(t, e.target, placedNamespaceObject(cp))

		e.resolver.children = e.target
		e.passes(t, 1)
		g.Expect(cp.Status.Adoption).To(BeNil())
		expectSwept(t, e.target, placedNamespaceObject(cp))
	})

	// The attach check needs no External Secrets kind on the target cluster, so an
	// adoption can run on one that serves no PushSecret.
	t.Run("a target cluster that serves no PushSecret", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptionExternalControlPlane()
		placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "edge")
		artifacts := slices.DeleteFunc(placedArtifacts(cp), func(o client.Object) bool {
			_, isPush := o.(*esov1alpha1.PushSecret)
			return isPush
		})
		e := newPlacedAdoptionEnv(t, cp, append(artifacts, placedNamespaceObject(cp))...)
		e.passes(t, 1)
		undeclareAdoption(cp)
		e.resolver.reader = interceptor.NewClient(e.target.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isPush := obj.(*esov1alpha1.PushSecret); isPush {
					return &meta.NoKindMatchError{GroupKind: esov1alpha1.SchemeGroupVersion.WithKind("PushSecret").GroupKind()}
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})

		e.passes(t, 1)
		g.Expect(cp.Status.Adoption).To(BeNil())
		expectSwept(t, e.target, append(artifacts, placedNamespaceObject(cp))...)
	})

	t.Run("a changed lifecycle keeps the namespace and the user's Secrets", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptionExternalControlPlane()
		placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "edge")
		inputs := placedAdoptionInputs(cp)
		e := newPlacedAdoptionEnv(t, cp, slices.Concat(inputs, placedArtifacts(cp), []client.Object{placedNamespaceObject(cp)})...)
		g.Expect(e.home.Create(t.Context(), placedNamespaceObject(cp))).To(Succeed())
		e.passes(t, 1)

		// The adoption is removed and declared again as External between two passes.
		cp.Spec.Services.Keystone.Namespace.Lifecycle = c5c3v1alpha1.ServiceNamespaceLifecycleExternal
		cp.Generation++
		e.passes(t, 1)
		g.Expect(cp.Status.Adoption.Placement).To(HaveValue(HaveField("Lifecycle", c5c3v1alpha1.ServiceNamespaceLifecycleExternal)))
		expectSwept(t, e.target, placedArtifacts(cp)...)
		expectPresent(t, e.target, append(inputs, placedNamespaceObject(cp))...)
		expectPresent(t, e.home, placedNamespaceObject(cp))
	})

	t.Run("a namespace another service declares stays", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptionExternalControlPlane()
		placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "edge")
		e := newPlacedAdoptionEnv(t, cp, append(placedArtifacts(cp), placedNamespaceObject(cp))...)
		g.Expect(e.home.Create(t.Context(), placedNamespaceObject(cp))).To(Succeed())
		e.passes(t, 1)
		undeclareAdoption(cp)
		cp.Spec.Services.Horizon = &c5c3v1alpha1.ServiceHorizonSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{Name: "identity", Lifecycle: "Managed"},
		}

		e.passes(t, 1)
		g.Expect(cp.Status.Adoption).To(BeNil())
		expectSwept(t, e.target, append(placedArtifacts(cp), placedNamespaceObject(cp))...)
		expectPresent(t, e.home, placedNamespaceObject(cp))
	})
}

// TestReconcileAdoption_RedeclaredPlacement pins an adoption that is removed and
// declared again with another placement between two passes: the recorded
// placement is released first, and until that succeeds the new one gets neither
// a record nor an object.
func TestReconcileAdoption_RedeclaredPlacement(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := adoptionExternalControlPlane()
	placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "edge")
	e := newPlacedAdoptionEnv(t, cp, placedAdoptionInputs(cp)...)
	e.passes(t, 2)
	expectPresent(t, e.target, placedNamespaceObject(cp))
	expectPresent(t, e.home, placedNamespaceObject(cp))
	g.Expect(adoptionJobExists(t, e.target, cp, attachDBCheckJobName(cp))).To(BeTrue())

	old := cp.DeepCopy()
	cp.Spec.Services.Keystone.Namespace.Name = "identity-next"
	cp.Spec.Services.Keystone.TargetClusterRef = nil
	cp.Generation++
	for _, obj := range placedAdoptionInputs(cp) {
		g.Expect(e.home.Create(t.Context(), obj)).To(Succeed())
	}
	next := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "identity-next"}}

	e.resolver.err = mcruntime.ErrClusterNotFound
	e.passes(t, 2)
	g.Expect(adoptionCondition(t, cp).Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	g.Expect(cp.Status.Adoption.Placement).To(HaveValue(HaveField("Namespace", "identity")))
	expectSwept(t, e.home, next)

	e.resolver.err = nil
	e.passes(t, 1)
	g.Expect(cp.Status.Adoption.Placement).To(HaveValue(Equal(c5c3v1alpha1.KeystoneAdoptionPlacementStatus{
		Namespace: "identity-next", Lifecycle: "Managed",
	})))
	g.Expect(adoptionJobExists(t, e.target, old, attachDBCheckJobName(cp))).To(BeFalse())
	expectSwept(t, e.target, placedNamespaceObject(old))
	expectSwept(t, e.home, placedNamespaceObject(old), next)

	e.passes(t, 1)
	expectPresent(t, e.home, next)
	g.Expect(adoptionJobExists(t, e.home, cp, attachDBCheckJobName(cp))).To(BeTrue())
}

// TestReconcileAdoption_NoRecordCallsNoResolver pins the cost of a ControlPlane
// that adopts nothing and records nothing: no cluster is resolved, no read
// bypasses the cache, and every cached read stays in its own namespace.
func TestReconcileAdoption_NoRecordCallsNoResolver(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := keystoneExternalControlPlane()
	cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{AttachCheckedInputs: "stale"}
	r, c := newAdoptionTestReconciler(t)
	resolver := &childrenResolver{children: c}
	r.Resolver = resolver
	namespaces := map[string]bool{}
	record := func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		namespaces[key.Namespace] = true
		return cl.Get(ctx, key, obj, opts...)
	}
	r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: record})
	r.APIReader = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("no uncached read expected")
		},
	})

	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(BeZero())
	g.Expect(cp.Status.Adoption).To(BeNil())
	g.Expect(resolver.names).To(BeEmpty())
	g.Expect(namespaces).To(Equal(map[string]bool{cp.Namespace: true}))
}
