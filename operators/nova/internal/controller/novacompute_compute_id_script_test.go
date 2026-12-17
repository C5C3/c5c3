// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	. "github.com/onsi/gomega"
)

// runSeedComputeID runs the seed script for node on the state directory dir and
// returns its output and error.
func runSeedComputeID(t *testing.T, dir, node string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	cmd := exec.CommandContext(t.Context(), "python3", "-c", seedComputeIDScript)
	cmd.Env = append(os.Environ(), "STATE_PATH="+dir, "NODE_NAME="+node,
		"HYPERVISOR_UUID_NAMESPACE="+hypervisorUUIDNamespace)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestSeedComputeIDScript(t *testing.T) {
	// What openstack-hypervisor-operator's hypervisorIDFromHostname returns for
	// the Node "node001" at the commit images/openstack-hypervisor-operator pins.
	const node001ID = "219c8140-8d88-5d43-820c-e1e08f0e4ce6"

	for _, node := range []string{"node001", "node001.example.com"} {
		t.Run("writes the UUID openstack-hypervisor-operator expects of "+node, func(t *testing.T) {
			g := NewGomegaWithT(t)
			dir := t.TempDir()

			out, err := runSeedComputeID(t, dir, node)

			g.Expect(err).NotTo(HaveOccurred(), out)
			g.Expect(os.ReadFile(filepath.Join(dir, "compute_id"))).To(BeEquivalentTo(node001ID)) //nolint:gosec // G304: dir is t.TempDir().
			entries, err := os.ReadDir(dir)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(entries).To(HaveLen(1), "the temporary file is gone")
		})
	}

	t.Run("keeps the identity a node already has and names both", func(t *testing.T) {
		g := NewGomegaWithT(t)
		dir := t.TempDir()
		const existing = "0c5f2a53-6a0b-4e0e-8f0b-2f6c1f1d7a10"
		g.Expect(os.WriteFile(filepath.Join(dir, "compute_id"), []byte(existing), 0o600)).To(Succeed())

		out, err := runSeedComputeID(t, dir, "node001")

		g.Expect(err).NotTo(HaveOccurred(), out)
		g.Expect(os.ReadFile(filepath.Join(dir, "compute_id"))).To(BeEquivalentTo(existing)) //nolint:gosec // G304: dir is t.TempDir().
		g.Expect(out).To(And(ContainSubstring(existing), ContainSubstring(node001ID)))
	})

	t.Run("fails when the state directory is missing", func(t *testing.T) {
		g := NewGomegaWithT(t)
		_, err := runSeedComputeID(t, filepath.Join(t.TempDir(), "absent"), "node001")
		g.Expect(err).To(HaveOccurred())
	})
}
