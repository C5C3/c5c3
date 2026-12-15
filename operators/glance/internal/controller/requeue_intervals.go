// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"time"

	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
)

// Glance-specific requeue intervals that no other operator shares.

// RequeueDatabaseWait is the interval for waiting on MariaDB CR readiness,
// db-sync Job completion, and a ready default backend before the database
// schema can be provisioned. These operations are moderately slow, so a
// longer interval avoids unnecessary API churn. It mirrors keystone's
// RequeueDatabaseWait.
var RequeueDatabaseWait = commonreconcile.PollInterval(30 * time.Second)

// RequeueUpgradeWait is the interval for polling upgrade Job completion.
// Upgrade Jobs (expand, migrate, contract) may take several minutes depending
// on database size. A moderate interval balances responsiveness with API load.
// It mirrors keystone's RequeueUpgradeWait.
var RequeueUpgradeWait = commonreconcile.PollInterval(30 * time.Second)
