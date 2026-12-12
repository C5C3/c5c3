// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	esov1alpha1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// adoptedTestKeystone returns fernetTestKeystone adopting a 2026.1 Keystone
// whose Fernet keys are in the Secret kolla-fernet-keys, with key rotation
// Paused and no credential keys declared.
func adoptedTestKeystone() *keystonev1alpha1.Keystone {
	ks := fernetTestKeystone()
	ks.Spec.CredentialKeys = keystonev1alpha1.CredentialKeysSpec{RotationSchedule: "0 0 * * 0", MaxActiveKeys: 3}
	ks.Spec.Adoption = &keystonev1alpha1.AdoptionSpec{
		InstalledRelease:    "2026.1",
		FernetKeysSecretRef: commonv1.SecretRefSpec{Name: "kolla-fernet-keys"},
		KeyRotation:         keystonev1alpha1.AdoptionKeyRotationPaused,
	}
	return ks
}

// importKeys returns n generated Fernet keys under the data keys 0 to n-1, the
// shape kubectl create secret generic --from-file gives a key repository.
func importKeys(t *testing.T, n int) map[string][]byte {
	t.Helper()
	data, err := generateKeysData(n)
	if err != nil {
		t.Fatalf("generateKeysData: %v", err)
	}
	return data
}

// importSecret returns the key import Secret name in the namespace of the test
// Keystones.
func importSecret(name string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Data:       data,
	}
}

// newAdoptionTestReconciler builds a reconciler over a fake client holding objs,
// with the given interceptor functions.
func newAdoptionTestReconciler(funcs interceptor.Funcs, objs ...client.Object) *KeystoneReconciler {
	s := fernetTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
	return &KeystoneReconciler{Client: c, Scheme: s, Recorder: record.NewFakeRecorder(20)}
}

// drainEvents returns every event the fake recorder holds.
func drainEvents(r *KeystoneReconciler) []string {
	var out []string
	events := r.Recorder.(*record.FakeRecorder).Events
	for {
		select {
		case e := <-events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func getSecret(g Gomega, c client.Client, name string) *corev1.Secret {
	s := &corev1.Secret{}
	g.Expect(c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, s)).To(Succeed())
	return s
}

func secretAbsent(g Gomega, c client.Client, name string) {
	err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, &corev1.Secret{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "Secret %s must not exist, got %v", name, err)
}

// scriptConfigMapExists expects a ConfigMap whose name starts with prefix, the
// hashed name the rotation flow gives its script ConfigMap.
func scriptConfigMapExists(g Gomega, c client.Client, prefix string) {
	var cms corev1.ConfigMapList
	g.Expect(c.List(context.Background(), &cms, client.InNamespace("default"))).To(Succeed())
	names := make([]string, 0, len(cms.Items))
	for _, cm := range cms.Items {
		names = append(names, cm.Name)
	}
	g.Expect(names).To(ContainElement(HavePrefix(prefix)), "the rotation script ConfigMap exists after the release")
}

// rotationRBACAbsent expects no ServiceAccount, Role or RoleBinding, the RBAC
// the rotation CronJobs run with.
func rotationRBACAbsent(g Gomega, c client.Client) {
	ctx := context.Background()
	var sas corev1.ServiceAccountList
	g.Expect(c.List(ctx, &sas, client.InNamespace("default"))).To(Succeed())
	g.Expect(sas.Items).To(BeEmpty(), "no rotation ServiceAccount while Paused")
	var roles rbacv1.RoleList
	g.Expect(c.List(ctx, &roles, client.InNamespace("default"))).To(Succeed())
	g.Expect(roles.Items).To(BeEmpty(), "no rotation Role while Paused")
	var bindings rbacv1.RoleBindingList
	g.Expect(c.List(ctx, &bindings, client.InNamespace("default"))).To(Succeed())
	g.Expect(bindings.Items).To(BeEmpty(), "no rotation RoleBinding while Paused")
}

func TestIsAdoptedAndKeyRotationPaused(t *testing.T) {
	g := NewWithT(t)
	ks := fernetTestKeystone()
	g.Expect(isAdopted(ks)).To(BeFalse())
	g.Expect(keyRotationPaused(ks)).To(BeFalse())

	ks = adoptedTestKeystone()
	g.Expect(isAdopted(ks)).To(BeTrue())
	g.Expect(keyRotationPaused(ks)).To(BeTrue())

	ks.Spec.Adoption.KeyRotation = ""
	g.Expect(keyRotationPaused(ks)).To(BeTrue(), "an empty keyRotation counts as Paused")

	ks.Spec.Adoption.KeyRotation = keystonev1alpha1.AdoptionKeyRotationReleased
	g.Expect(keyRotationPaused(ks)).To(BeFalse())
}

func TestReconcileFernetKeys_Adopted_ImportMissing(t *testing.T) {
	g := NewWithT(t)
	ks := adoptedTestKeystone()
	r := newAdoptionTestReconciler(interceptor.Funcs{}, ks)

	result, err := r.reconcileFernetKeys(context.Background(), r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}))

	cond := meta.FindStatusCondition(ks.Status.Conditions, "FernetKeysReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("KeyImportPending"))
	g.Expect(cond.Message).To(ContainSubstring("kolla-fernet-keys"))

	secretAbsent(g, r.Client, "test-keystone-fernet-keys")
	g.Expect(drainEvents(r)).To(BeEmpty())
}

func TestReconcileFernetKeys_Adopted_EmptyImportInvalid(t *testing.T) {
	g := NewWithT(t)
	ks := adoptedTestKeystone()
	r := newAdoptionTestReconciler(interceptor.Funcs{}, ks, importSecret("kolla-fernet-keys", nil))

	result, err := r.reconcileFernetKeys(context.Background(), r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}))

	cond := meta.FindStatusCondition(ks.Status.Conditions, "FernetKeysReady")
	g.Expect(cond.Reason).To(Equal("KeyImportInvalid"))
	g.Expect(cond.Message).To(ContainSubstring("key count out of range: got 0, want [2, 3]"))
	g.Expect(cond.Message).NotTo(ContainSubstring("maxActiveKeys"), "the hint is for a count above the maximum")
	g.Expect(drainEvents(r)).To(ConsistOf(ContainSubstring("Warning KeyImportInvalid")))
	secretAbsent(g, r.Client, "test-keystone-fernet-keys")
}

// TestReconcileFernetKeys_Adopted_InvalidImportNamesKeyNotValue pins that the
// condition message and the event name the Secret and the data key, never the
// key value, and that the Warning is emitted once while the import stays the
// same.
func TestReconcileFernetKeys_Adopted_InvalidImportNamesKeyNotValue(t *testing.T) {
	g := NewWithT(t)
	ks := adoptedTestKeystone()
	data := importKeys(t, 2)
	data["1"] = append(data["1"], '\n')
	value := strings.TrimSpace(string(data["1"]))
	r := newAdoptionTestReconciler(interceptor.Funcs{}, ks, importSecret("kolla-fernet-keys", data))

	_, err := r.reconcileFernetKeys(context.Background(), r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())

	cond := meta.FindStatusCondition(ks.Status.Conditions, "FernetKeysReady")
	g.Expect(cond.Reason).To(Equal("KeyImportInvalid"))
	for _, text := range append([]string{cond.Message}, drainEvents(r)...) {
		g.Expect(text).To(ContainSubstring("kolla-fernet-keys"))
		g.Expect(text).To(ContainSubstring(`key "1"`))
		g.Expect(text).To(ContainSubstring("invalid key format"))
		g.Expect(text).NotTo(ContainSubstring(value))
	}

	_, err = r.reconcileFernetKeys(context.Background(), r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(drainEvents(r)).To(BeEmpty(), "the Warning is emitted when the condition turns, not on every pass")
}

func TestReconcileFernetKeys_Adopted_TooManyKeysHint(t *testing.T) {
	g := NewWithT(t)
	ks := adoptedTestKeystone()
	r := newAdoptionTestReconciler(interceptor.Funcs{}, ks, importSecret("kolla-fernet-keys", importKeys(t, 4)))

	_, err := r.reconcileFernetKeys(context.Background(), r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())
	cond := meta.FindStatusCondition(ks.Status.Conditions, "FernetKeysReady")
	g.Expect(cond.Message).To(ContainSubstring("got 4, want [2, 3]"))
	g.Expect(cond.Message).To(ContainSubstring(
		"raise spec.fernet.maxActiveKeys to the [fernet_tokens] max_active_keys of the existing Keystone"))
}

// TestReconcileFernetKeys_Adopted_ValidImport covers the paused import: the key
// Secret holds the imported keys, the backup PushSecret exists, and no rotation
// object exists.
func TestReconcileFernetKeys_Adopted_ValidImport(t *testing.T) {
	g := NewWithT(t)
	ks := adoptedTestKeystone()
	data := importKeys(t, 2)
	r := newAdoptionTestReconciler(interceptor.Funcs{}, ks, importSecret("kolla-fernet-keys", data))

	result, err := r.reconcileFernetKeys(context.Background(), r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}))

	target := getSecret(g, r.Client, "test-keystone-fernet-keys")
	g.Expect(target.Data).To(Equal(data))
	g.Expect(target.Labels).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))
	g.Expect(target.OwnerReferences).To(HaveLen(1))

	cond := meta.FindStatusCondition(ks.Status.Conditions, "FernetKeysReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("FernetKeysImported"))
	g.Expect(cond.Message).To(Equal("Fernet keys follow Secret kolla-fernet-keys; key rotation is paused"))

	events := drainEvents(r)
	g.Expect(events).To(ConsistOf(ContainSubstring("Normal FernetKeysImported")))
	g.Expect(strings.Join(events, "\n")).NotTo(ContainSubstring("FernetKeysGenerated"))

	ps := &esov1alpha1.PushSecret{}
	g.Expect(r.Client.Get(context.Background(),
		client.ObjectKey{Namespace: "default", Name: "test-keystone-fernet-keys-backup"}, ps)).To(Succeed())

	err = r.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "test-keystone-fernet-rotate"}, &batchv1.CronJob{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "no rotation CronJob while Paused")
	secretAbsent(g, r.Client, fernetStagingSecretName(ks))
	var cms corev1.ConfigMapList
	g.Expect(r.Client.List(context.Background(), &cms, client.InNamespace("default"))).To(Succeed())
	g.Expect(cms.Items).To(BeEmpty(), "no rotation script ConfigMap while Paused")
	rotationRBACAbsent(g, r.Client)
}

// TestReconcileFernetKeys_Adopted_ImportUpdated covers the re-import after a
// rotation on the existing Keystone: a changed import replaces the data and
// emits a second event, an unchanged one writes nothing, and an invalid one
// leaves the data in place.
func TestReconcileFernetKeys_Adopted_ImportUpdated(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	ks := adoptedTestKeystone()
	updates := 0
	r := newAdoptionTestReconciler(interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				updates++
			}
			return c.Update(ctx, obj, opts...)
		},
	}, ks, importSecret("kolla-fernet-keys", importKeys(t, 2)))

	_, err := r.reconcileFernetKeys(ctx, r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(drainEvents(r)).To(HaveLen(1))

	_, err = r.reconcileFernetKeys(ctx, r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(updates).To(BeZero(), "an unchanged import writes nothing")
	g.Expect(drainEvents(r)).To(BeEmpty())

	rotated := importKeys(t, 3)
	source := getSecret(g, r.Client, "kolla-fernet-keys")
	source.Data = rotated
	g.Expect(r.Client.Update(ctx, source)).To(Succeed())
	updates = 0

	_, err = r.reconcileFernetKeys(ctx, r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(getSecret(g, r.Client, "test-keystone-fernet-keys").Data).To(Equal(rotated))
	g.Expect(updates).To(Equal(1))
	g.Expect(drainEvents(r)).To(ConsistOf(ContainSubstring("Normal FernetKeysImported")))

	source = getSecret(g, r.Client, "kolla-fernet-keys")
	source.Data = map[string][]byte{"0": []byte("short")}
	g.Expect(r.Client.Update(ctx, source)).To(Succeed())

	_, err = r.reconcileFernetKeys(ctx, r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(getSecret(g, r.Client, "test-keystone-fernet-keys").Data).To(Equal(rotated),
		"an invalid import keeps the data the key Secret holds")
	cond := meta.FindStatusCondition(ks.Status.Conditions, "FernetKeysReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("KeyImportInvalid"))
}

// TestReconcileImportedKeys_ErrorsWrapped pins the wraps of a failed read of the
// import Secret, a failed write of the key Secret and a failed write of its
// backup PushSecret; none sets KeyImportInvalid or FernetKeysReady=True.
func TestReconcileImportedKeys_ErrorsWrapped(t *testing.T) {
	boom := errors.New("boom")
	conflict := apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, "test-keystone-fernet-keys", boom)
	alreadyExists := apierrors.NewAlreadyExists(schema.GroupResource{Resource: "secrets"}, "test-keystone-fernet-keys")
	staleTarget := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "test-keystone-fernet-keys", Namespace: "default"},
		Data:       map[string][]byte{"0": []byte("stale")},
	}

	for _, tc := range []struct {
		name    string
		funcs   interceptor.Funcs
		objs    func(t *testing.T) []client.Object
		wantSub string
		wantIs  func(error) bool
	}{
		{
			name: "import read fails",
			funcs: interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == "kolla-fernet-keys" {
					return boom
				}
				return c.Get(ctx, key, obj, opts...)
			}},
			objs:    func(*testing.T) []client.Object { return nil },
			wantSub: "getting key import Secret default/kolla-fernet-keys: boom",
			wantIs:  func(err error) bool { return errors.Is(err, boom) },
		},
		{
			name: "update conflicts",
			funcs: interceptor.Funcs{Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
				return conflict
			}},
			objs: func(t *testing.T) []client.Object {
				return []client.Object{importSecret("kolla-fernet-keys", importKeys(t, 2)), staleTarget.DeepCopy()}
			},
			wantSub: "updating Secret default/test-keystone-fernet-keys from the key import",
			wantIs:  apierrors.IsConflict,
		},
		{
			name: "create meets an existing Secret",
			funcs: interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				return alreadyExists
			}},
			objs: func(t *testing.T) []client.Object {
				return []client.Object{importSecret("kolla-fernet-keys", importKeys(t, 2))}
			},
			wantSub: "creating Secret default/test-keystone-fernet-keys from the key import",
			wantIs:  apierrors.IsAlreadyExists,
		},
		{
			name: "backup PushSecret fails",
			funcs: interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				if co, ok := obj.(client.Object); ok && co.GetObjectKind().GroupVersionKind().Kind == "PushSecret" {
					return boom
				}
				return c.Apply(ctx, obj, opts...)
			}},
			objs: func(t *testing.T) []client.Object {
				return []client.Object{importSecret("kolla-fernet-keys", importKeys(t, 2))}
			},
			wantSub: "ensuring pushsecret test-keystone-fernet-keys-backup",
			wantIs:  func(err error) bool { return errors.Is(err, boom) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			ks := adoptedTestKeystone()
			r := newAdoptionTestReconciler(tc.funcs, append(tc.objs(t), ks)...)

			_, err := r.reconcileFernetKeys(context.Background(), r.Client, ks, "cfg", "")
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(tc.wantSub))
			g.Expect(tc.wantIs(err)).To(BeTrue(), "the cause must survive the wrap: %v", err)
			cond := meta.FindStatusCondition(ks.Status.Conditions, "FernetKeysReady")
			if cond != nil {
				g.Expect(cond.Reason).NotTo(Equal("KeyImportInvalid"))
				g.Expect(cond.Status).NotTo(Equal(metav1.ConditionTrue), "no FernetKeysReady=True after a failed write")
			}
		})
	}
}

// TestReconcileFernetKeys_AdoptedReleased covers the release: the rotation flow
// takes over the imported keys, a later change of the import is ignored, and a
// deleted key Secret is imported again instead of generated.
func TestReconcileFernetKeys_AdoptedReleased(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	ks := adoptedTestKeystone()
	data := importKeys(t, 2)
	r := newAdoptionTestReconciler(interceptor.Funcs{}, ks, importSecret("kolla-fernet-keys", data))

	_, err := r.reconcileFernetKeys(ctx, r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())
	drainEvents(r)

	ks.Spec.Adoption.KeyRotation = keystonev1alpha1.AdoptionKeyRotationReleased
	ks.Spec.Fernet.Suspend = true
	result, err := r.reconcileFernetKeys(ctx, r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}))

	cond := meta.FindStatusCondition(ks.Status.Conditions, "FernetKeysReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("FernetKeysAvailable"))
	cronJob := &batchv1.CronJob{}
	g.Expect(r.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-keystone-fernet-rotate"}, cronJob)).To(Succeed())
	g.Expect(*cronJob.Spec.Suspend).To(BeTrue(), "the CronJob follows spec.fernet.suspend")
	getSecret(g, r.Client, fernetStagingSecretName(ks))
	scriptConfigMapExists(g, r.Client, "test-keystone-fernet-rotate-script-")
	g.Expect(getSecret(g, r.Client, "test-keystone-fernet-keys").Data).To(Equal(data))

	source := getSecret(g, r.Client, "kolla-fernet-keys")
	source.Data = importKeys(t, 3)
	g.Expect(r.Client.Update(ctx, source)).To(Succeed())
	_, err = r.reconcileFernetKeys(ctx, r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(getSecret(g, r.Client, "test-keystone-fernet-keys").Data).To(Equal(data),
		"after the release the import Secret is no longer read")

	g.Expect(r.Client.Delete(ctx, getSecret(g, r.Client, "test-keystone-fernet-keys"))).To(Succeed())
	drainEvents(r)
	result, err = r.reconcileFernetKeys(ctx, r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}))
	g.Expect(getSecret(g, r.Client, "test-keystone-fernet-keys").Data).To(Equal(source.Data),
		"a deleted key Secret is imported again")
	cond = meta.FindStatusCondition(ks.Status.Conditions, "FernetKeysReady")
	g.Expect(cond.Reason).To(Equal("FernetKeysImported"))
	g.Expect(cond.Message).To(ContainSubstring("key rotation is released"))
	events := drainEvents(r)
	g.Expect(events).To(ConsistOf(ContainSubstring("Normal FernetKeysImported")))
	g.Expect(strings.Join(events, "\n")).NotTo(ContainSubstring("FernetKeysGenerated"))
}

// TestReconcileCredentialKeys_AdoptedPausedNullKey covers an adoption without
// credentialKeysSecretRef: an empty key Secret, CredentialKeysNullKey, and no
// PushSecret, CronJob or generated keys. A key Secret that holds data is left
// alone.
func TestReconcileCredentialKeys_AdoptedPausedNullKey(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	ks := adoptedTestKeystone()
	r := newAdoptionTestReconciler(interceptor.Funcs{}, ks)

	result, err := r.reconcileCredentialKeys(ctx, r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}))

	target := getSecret(g, r.Client, "test-keystone-credential-keys")
	g.Expect(target.Data).To(BeEmpty())
	g.Expect(target.OwnerReferences).To(HaveLen(1))
	cond := meta.FindStatusCondition(ks.Status.Conditions, "CredentialKeysReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("CredentialKeysNullKey"))
	g.Expect(cond.Message).To(Equal(
		"No credential key repository is declared; Keystone encrypts credentials with the null key until key rotation is released"))
	g.Expect(drainEvents(r)).To(BeEmpty(), "no CredentialKeysGenerated event while Paused")

	err = r.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-keystone-credential-keys-backup"}, &esov1alpha1.PushSecret{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "no backup PushSecret for the null key")
	err = r.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-keystone-credential-rotate"}, &batchv1.CronJob{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "no rotation CronJob while Paused")
	secretAbsent(g, r.Client, credentialStagingSecretName(ks))
	rotationRBACAbsent(g, r.Client)

	held := importKeys(t, 3)
	target.Data = held
	g.Expect(r.Client.Update(ctx, target)).To(Succeed())
	_, err = r.reconcileCredentialKeys(ctx, r.Client, ks, "cfg", "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(getSecret(g, r.Client, "test-keystone-credential-keys").Data).To(Equal(held),
		"a key Secret that holds data is never touched")
}

// TestReconcileCredentialKeys_AdoptedPausedImport covers an adoption with
// credentialKeysSecretRef: absent, empty, invalid and valid imports behave as
// the Fernet ones, with CredentialKeysImported on success.
func TestReconcileCredentialKeys_AdoptedPausedImport(t *testing.T) {
	withRef := func() *keystonev1alpha1.Keystone {
		ks := adoptedTestKeystone()
		ks.Spec.Adoption.CredentialKeysSecretRef = &commonv1.SecretRefSpec{Name: "kolla-credential-keys"}
		return ks
	}

	t.Run("absent", func(t *testing.T) {
		g := NewWithT(t)
		ks := withRef()
		r := newAdoptionTestReconciler(interceptor.Funcs{}, ks)
		result, err := r.reconcileCredentialKeys(context.Background(), r.Client, ks, "cfg", "")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}))
		cond := meta.FindStatusCondition(ks.Status.Conditions, "CredentialKeysReady")
		g.Expect(cond.Reason).To(Equal("KeyImportPending"))
		g.Expect(cond.Message).To(ContainSubstring("kolla-credential-keys"))
		secretAbsent(g, r.Client, "test-keystone-credential-keys")
	})

	t.Run("empty", func(t *testing.T) {
		g := NewWithT(t)
		ks := withRef()
		r := newAdoptionTestReconciler(interceptor.Funcs{}, ks, importSecret("kolla-credential-keys", nil))
		_, err := r.reconcileCredentialKeys(context.Background(), r.Client, ks, "cfg", "")
		g.Expect(err).NotTo(HaveOccurred())
		cond := meta.FindStatusCondition(ks.Status.Conditions, "CredentialKeysReady")
		g.Expect(cond.Reason).To(Equal("KeyImportInvalid"))
		g.Expect(cond.Message).To(ContainSubstring("key count out of range: got 0, want [2, 3]"))
		secretAbsent(g, r.Client, "test-keystone-credential-keys")
	})

	t.Run("invalid", func(t *testing.T) {
		g := NewWithT(t)
		ks := withRef()
		data := importKeys(t, 2)
		data["primary"] = data["1"]
		delete(data, "1")
		r := newAdoptionTestReconciler(interceptor.Funcs{}, ks, importSecret("kolla-credential-keys", data))
		_, err := r.reconcileCredentialKeys(context.Background(), r.Client, ks, "cfg", "")
		g.Expect(err).NotTo(HaveOccurred())
		cond := meta.FindStatusCondition(ks.Status.Conditions, "CredentialKeysReady")
		g.Expect(cond.Reason).To(Equal("KeyImportInvalid"))
		g.Expect(cond.Message).To(ContainSubstring(`key "primary"`))
		g.Expect(cond.Message).NotTo(ContainSubstring(string(data["primary"])))
		g.Expect(drainEvents(r)).To(ConsistOf(ContainSubstring("Warning KeyImportInvalid")))
	})

	t.Run("valid", func(t *testing.T) {
		g := NewWithT(t)
		ks := withRef()
		data := importKeys(t, 3)
		r := newAdoptionTestReconciler(interceptor.Funcs{}, ks, importSecret("kolla-credential-keys", data))
		result, err := r.reconcileCredentialKeys(context.Background(), r.Client, ks, "cfg", "")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(getSecret(g, r.Client, "test-keystone-credential-keys").Data).To(Equal(data))
		cond := meta.FindStatusCondition(ks.Status.Conditions, "CredentialKeysReady")
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(cond.Reason).To(Equal("CredentialKeysImported"))
		g.Expect(cond.Message).To(Equal("Credential keys follow Secret kolla-credential-keys; key rotation is paused"))
		g.Expect(drainEvents(r)).To(ConsistOf(ContainSubstring("Normal CredentialKeysImported")))
		g.Expect(r.Client.Get(context.Background(),
			client.ObjectKey{Namespace: "default", Name: "test-keystone-credential-keys-backup"}, &esov1alpha1.PushSecret{})).To(Succeed())
		err = r.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "test-keystone-credential-rotate"}, &batchv1.CronJob{})
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})
}

// TestReconcileCredentialKeys_AdoptedReleased covers the release: an empty key
// Secret is filled with generated keys first, then the rotation flow runs with
// the backup PushSecret and the CronJob; imported keys stay as they are; and a
// deleted key Secret is imported again or generated, by whether credential
// keys are declared.
func TestReconcileCredentialKeys_AdoptedReleased(t *testing.T) {
	released := func(ks *keystonev1alpha1.Keystone) {
		ks.Spec.Adoption.KeyRotation = keystonev1alpha1.AdoptionKeyRotationReleased
	}

	t.Run("null key filled", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		ks := adoptedTestKeystone()
		ks.Spec.CredentialKeys.MaxActiveKeys = 4
		r := newAdoptionTestReconciler(interceptor.Funcs{}, ks)
		_, err := r.reconcileCredentialKeys(ctx, r.Client, ks, "cfg", "")
		g.Expect(err).NotTo(HaveOccurred())

		released(ks)
		result, err := r.reconcileCredentialKeys(ctx, r.Client, ks, "cfg", "")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}))
		filled := getSecret(g, r.Client, "test-keystone-credential-keys").Data
		g.Expect(filled).To(HaveLen(4), "spec.credentialKeys.maxActiveKeys keys")
		g.Expect(validateRotationOutput(filled, 4, 4)).To(Succeed())
		cond := meta.FindStatusCondition(ks.Status.Conditions, "CredentialKeysReady")
		g.Expect(cond.Reason).To(Equal("GeneratingKeys"))
		g.Expect(drainEvents(r)).To(ConsistOf(ContainSubstring("Normal CredentialKeysGenerated")))

		result, err = r.reconcileCredentialKeys(ctx, r.Client, ks, "cfg", "")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		cond = meta.FindStatusCondition(ks.Status.Conditions, "CredentialKeysReady")
		g.Expect(cond.Reason).To(Equal("CredentialKeysAvailable"))
		cronJob := &batchv1.CronJob{}
		g.Expect(r.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-keystone-credential-rotate"}, cronJob)).To(Succeed())
		g.Expect(*cronJob.Spec.Suspend).To(BeFalse())
		g.Expect(r.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-keystone-credential-keys-backup"}, &esov1alpha1.PushSecret{})).To(Succeed())
		getSecret(g, r.Client, credentialStagingSecretName(ks))
		scriptConfigMapExists(g, r.Client, "test-keystone-credential-rotate-script-")
		g.Expect(getSecret(g, r.Client, "test-keystone-credential-keys").Data).To(Equal(filled))
	})

	t.Run("imported keys kept", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		ks := adoptedTestKeystone()
		ks.Spec.Adoption.CredentialKeysSecretRef = &commonv1.SecretRefSpec{Name: "kolla-credential-keys"}
		data := importKeys(t, 2)
		r := newAdoptionTestReconciler(interceptor.Funcs{}, ks, importSecret("kolla-credential-keys", data))
		_, err := r.reconcileCredentialKeys(ctx, r.Client, ks, "cfg", "")
		g.Expect(err).NotTo(HaveOccurred())
		drainEvents(r)

		released(ks)
		result, err := r.reconcileCredentialKeys(ctx, r.Client, ks, "cfg", "")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(getSecret(g, r.Client, "test-keystone-credential-keys").Data).To(Equal(data))
		g.Expect(drainEvents(r)).To(BeEmpty(), "no CredentialKeysGenerated for imported keys")
		cond := meta.FindStatusCondition(ks.Status.Conditions, "CredentialKeysReady")
		g.Expect(cond.Reason).To(Equal("CredentialKeysAvailable"))

		g.Expect(r.Client.Delete(ctx, getSecret(g, r.Client, "test-keystone-credential-keys"))).To(Succeed())
		result, err = r.reconcileCredentialKeys(ctx, r.Client, ks, "cfg", "")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}))
		g.Expect(getSecret(g, r.Client, "test-keystone-credential-keys").Data).To(Equal(data),
			"a deleted key Secret is imported again from the declared Secret")
		g.Expect(drainEvents(r)).To(ConsistOf(ContainSubstring("Normal CredentialKeysImported")))
	})

	t.Run("deleted without a declaration generates", func(t *testing.T) {
		g := NewWithT(t)
		ks := adoptedTestKeystone()
		released(ks)
		r := newAdoptionTestReconciler(interceptor.Funcs{}, ks)
		result, err := r.reconcileCredentialKeys(context.Background(), r.Client, ks, "cfg", "")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}))
		g.Expect(getSecret(g, r.Client, "test-keystone-credential-keys").Data).To(HaveLen(3))
		g.Expect(drainEvents(r)).To(ConsistOf(ContainSubstring("Normal CredentialKeysGenerated")))
	})

	t.Run("fill write fails", func(t *testing.T) {
		g := NewWithT(t)
		ks := adoptedTestKeystone()
		released(ks)
		empty := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "test-keystone-credential-keys", Namespace: "default"}}
		r := newAdoptionTestReconciler(interceptor.Funcs{
			Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
				return errors.New("boom")
			},
		}, ks, empty)
		_, err := r.reconcileCredentialKeys(context.Background(), r.Client, ks, "cfg", "")
		g.Expect(err).To(MatchError(ContainSubstring("filling credential keys secret test-keystone-credential-keys: boom")))
		g.Expect(drainEvents(r)).To(BeEmpty())
	})
}
