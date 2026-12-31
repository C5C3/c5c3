// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"testing"
	"time"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestSchemeBuilderRegistersDatabaseRestore(t *testing.T) {
	g := NewGomegaWithT(t)
	s := runtime.NewScheme()
	g.Expect(AddToScheme(s)).To(Succeed())
	for _, kind := range []string{"DatabaseRestore", "DatabaseRestoreList"} {
		_, err := s.New(schema.GroupVersionKind{Group: "c5c3.io", Version: "v1alpha1", Kind: kind})
		g.Expect(err).NotTo(HaveOccurred(), kind)
	}
}

// A copy from the cache must not share the lists and times of its original: the
// controller edits the status of the copy.
func TestDatabaseRestore_DeepCopyIsIndependent(t *testing.T) {
	g := NewGomegaWithT(t)
	taken := metav1.NewTime(time.Date(2026, 1, 15, 2, 0, 0, 0, time.UTC))
	restore := &DatabaseRestore{
		Spec: DatabaseRestoreSpec{Services: []DatabaseServiceName{"keystone"}},
		Status: DatabaseRestoreStatus{Dumps: []DatabaseRestoreDumpStatus{{
			Namespace: "openstack", Name: "openstack-db", TakenAt: taken.DeepCopy(),
			Releases: []DatabaseRestoreRelease{{Service: "keystone", Release: "2026.1"}},
		}}},
	}

	clone := restore.DeepCopy()
	clone.Spec.Services[0] = "nova"
	clone.Status.Dumps[0].TakenAt.Time = taken.Add(time.Hour)
	clone.Status.Dumps[0].Releases[0].Release = "2026.2"

	g.Expect(restore.Spec.Services).To(HaveExactElements(DatabaseServiceName("keystone")))
	g.Expect(restore.Status.Dumps[0].TakenAt.Time).To(Equal(taken.Time))
	g.Expect(restore.Status.Dumps[0].Releases[0].Release).To(Equal("2026.1"))
}
