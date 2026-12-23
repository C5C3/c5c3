// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package errortracking turns the spec.errorTracking block of a service
// resource into the environment variables that the Sentry hook of the service
// images reads (nix/lib/sentry/cobaltcore_sentry.py). It also describes the
// readiness gate for the Secret that holds the DSN, and hashes the DSN, so an
// operator can roll the pods that read it.
package errortracking
