// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"time"

	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
)

// Neutron-specific requeue intervals that no other operator shares.

// RequeueDatabaseWait is the interval for waiting on MariaDB CR readiness and
// db-sync Job completion before the database schema can be provisioned, and
// for holding the finalizer while the MariaDB CRs tear down. These operations
// are moderately slow, so a longer interval avoids unnecessary API churn.
var RequeueDatabaseWait = commonreconcile.PollInterval(30 * time.Second)

// RequeueUpgradeWait is the interval for polling upgrade Job completion.
// Upgrade Jobs (expand, migrate, contract) may take several minutes depending
// on database size. A moderate interval balances responsiveness with API load.
// It mirrors keystone's RequeueUpgradeWait.
var RequeueUpgradeWait = commonreconcile.PollInterval(30 * time.Second)
