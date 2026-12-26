// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// An external test package: testutil imports the package under test.
package multicluster_test

import (
	"testing"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
)

func TestTheKubeconfigProviderReportsItsErrors(t *testing.T) {
	testutil.AssertControllersReportErrors(t, ".")
}
