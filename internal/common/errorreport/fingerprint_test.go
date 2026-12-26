// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package errorreport

import (
	"testing"

	"github.com/onsi/gomega"
)

func TestNormalize(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		message                              string
		crName, namespace, operatorNamespace string
		want                                 string
	}{
		{
			name:    "an empty message stays empty",
			crName:  "keystone",
			message: "",
			want:    "",
		},
		{
			name:    "empty names replace nothing",
			message: `getting "keystone" in openstack: not found`,
			want:    `getting "keystone" in openstack: not found`,
		},
		{
			name:      "an API group stays",
			crName:    "keystone",
			namespace: "openstack",
			message:   `keystones.keystone.openstack.c5c3.io "keystone" not found`,
			want:      `keystones.keystone.openstack.c5c3.io "<name>" not found`,
		},
		{
			name:      "the host name of a Service",
			crName:    "keystone",
			namespace: "openstack",
			message:   "http://keystone.openstack.svc:5000",
			want:      "http://<name>.<namespace>.svc:<n>",
		},
		{
			name:      "a name inside a longer word stays",
			crName:    "nova",
			namespace: "os",
			message:   "supernova novae nova2 nova-api os_type osd",
			want:      "supernova novae nova2 <name>-api <namespace>_type osd",
		},
		{
			name:              "the longest name wins",
			crName:            "keystone",
			namespace:         "openstack",
			operatorNamespace: "keystone-system",
			message:           "keystone in openstack, operator in keystone-system",
			want:              "<name> in <namespace>, operator in <operator-namespace>",
		},
		{
			name:              "the operator runs in the namespace of the request",
			crName:            "keystone",
			namespace:         "openstack",
			operatorNamespace: "openstack",
			message:           "secret openstack/keystone-db",
			want:              "secret <namespace>/<name>-db",
		},
		{
			name:              "a name never matches inside a placeholder",
			crName:            "namespace",
			namespace:         "name",
			operatorNamespace: "operator",
			message:           "name/namespace of operator",
			want:              "<namespace>/<name> of <operator-namespace>",
		},
		{
			name:    "a UUID",
			message: "volume 5f0c7e73-1b2a-4c3d-8e9f-0a1b2c3d4e5f is gone",
			want:    "volume <uuid> is gone",
		},
		{
			name:    "an IPv4 address keeps a short port",
			message: "dial tcp 10.96.0.1:443: connect: connection refused",
			want:    "dial tcp <ip>:443: connect: connection refused",
		},
		{
			name:    "a hexadecimal word needs eight characters and a digit",
			message: "keystone-7d9f8b6c5d-abcde deadbeef 7d9f8b6 7D9F8B6C5D",
			want:    "keystone-<hex>-abcde deadbeef 7d9f8b6 7D9F8B6C5D",
		},
		{
			name:    "a digit run of four or more",
			message: "resourceVersion 48213, 999 left",
			want:    "resourceVersion <n>, 999 left",
		},
		{
			name:    "the status 401 stays",
			message: "unexpected status 401",
			want:    "unexpected status 401",
		},
		{
			name:    "the status 503 stays",
			message: "unexpected status 503",
			want:    "unexpected status 503",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			g.Expect(normalize(tc.message, tc.crName, tc.namespace, tc.operatorNamespace)).To(gomega.Equal(tc.want))
		})
	}
}

// The API server names the ServiceAccount of the operator in a forbidden error.
// The CR keystone shares a word with it, the CR cp-keystone does not.
func TestNormalize_OneErrorOfTwoResourcesHasOneText(t *testing.T) {
	g := gomega.NewWithT(t)
	forbidden := func(name, namespace string) string {
		return normalize(`ensuring fernet rotation cronjob: getting CronJob `+namespace+`/`+name+`-fernet-rotate: `+
			`cronjobs.batch "`+name+`-fernet-rotate" is forbidden: `+
			`User "system:serviceaccount:keystone-system:keystone-operator" cannot get resource "cronjobs" `+
			`in API group "batch" in the namespace "`+namespace+`"`, name, namespace, "keystone-system")
	}

	want := `ensuring fernet rotation cronjob: getting CronJob <namespace>/<name>-fernet-rotate: ` +
		`cronjobs.batch "<name>-fernet-rotate" is forbidden: ` +
		`User "system:serviceaccount:<operator-namespace>:keystone-operator" cannot get resource "cronjobs" ` +
		`in API group "batch" in the namespace "<namespace>"`
	g.Expect(forbidden("keystone", "openstack")).To(gomega.Equal(want))
	g.Expect(forbidden("cp-keystone", "tenant-b")).To(gomega.Equal(want))
}
