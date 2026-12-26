// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package errorreport sends the errors of an operator process to a
// Sentry-compatible backend. It is off unless SENTRY_DSN is set.
//
// Three things become events:
//
//   - an error that a reconciler keeps returning for one request, once the
//     request has failed for Options.ReportAfter without a success
//   - a panic that reaches utilruntime.PanicHandlers
//   - an error that ends the process
//
// A failure that a controller records only in a status condition, and an error
// that is only logged, leave no event.
//
// The package internal/common/errortracking is about other processes: it renders
// the environment variables that switch on error tracking in the pods of a
// service.
package errorreport
