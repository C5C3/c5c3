// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	. "github.com/onsi/gomega"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// operatorRole reads the ClusterRole controller-gen renders from the RBAC markers.
func operatorRole(g *WithT) *rbacv1.ClusterRole {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "role.yaml"))
	g.Expect(err).NotTo(HaveOccurred())
	role := &rbacv1.ClusterRole{}
	g.Expect(yaml.Unmarshal(data, role)).To(Succeed())
	return role
}

// grantedVerbs returns the verbs the role holds on a resource, over all rules that reach
// it. It matches by membership, so a rule controller-gen merged with another resource, or
// a wildcard, still counts.
func grantedVerbs(role *rbacv1.ClusterRole, group, resource string) []string {
	var verbs []string
	for _, rule := range role.Rules {
		if (slices.Contains(rule.APIGroups, group) || slices.Contains(rule.APIGroups, "*")) &&
			(slices.Contains(rule.Resources, resource) || slices.Contains(rule.Resources, "*")) {
			verbs = append(verbs, rule.Verbs...)
		}
	}
	slices.Sort(verbs)
	return slices.Compact(verbs)
}

// TestRBAC_NoDeploymentGrant guards least privilege on Deployments: since the
// K-ORC restart was removed, the operator holds no verb on any Deployment, so no
// ClusterRole rule may reach apps/deployments. The chart's ClusterRole mirrors config/rbac/role.yaml (make
// verify-helm-rbac), so this covers the shipped chart too.
func TestRBAC_NoDeploymentGrant(t *testing.T) {
	g := NewGomegaWithT(t)
	g.Expect(grantedVerbs(operatorRole(g), "apps", "deployments")).To(BeEmpty(),
		"the operator holds no verb on any Deployment")
}

// TestRBAC_DatabaseBackupGrants pins the grants the dumps of a managed MariaDB need. The
// operator records the last counted Job with a patch of the ControlPlane, and a role without
// that verb would leave the metrics empty with nothing but an event to say so. It creates
// the volume of the dumps and can never delete one.
func TestRBAC_DatabaseBackupGrants(t *testing.T) {
	g := NewGomegaWithT(t)
	role := operatorRole(g)

	g.Expect(grantedVerbs(role, "c5c3.io", "controlplanes")).To(ContainElement("patch"))
	g.Expect(grantedVerbs(role, "batch", "cronjobs")).To(
		ConsistOf("create", "delete", "get", "list", "patch", "watch"))
	g.Expect(grantedVerbs(role, "", "persistentvolumeclaims")).To(ConsistOf("create", "get", "patch"))
}
