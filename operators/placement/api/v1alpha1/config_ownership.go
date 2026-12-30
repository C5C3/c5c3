// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import "github.com/c5c3/cobaltcore/internal/common/config"

// The owned-config-key registry below records the placement.conf keys the
// operator computes and renders, so the post-merge health guard can reason about
// user overrides from one source of truth.
//
// Two rules govern what belongs here:
//
//   - The registry is static. Conditionally rendered keys — the
//     [keystone_authtoken] region_name / memcached_servers / use_oslo_cache
//     keys, which keystoneauth.Section emits only for a CR that configures them,
//     the [cache] section, which is rendered only for a cache with TLS, the
//     [DEFAULT] default_log_levels / log_config_append pair, which the renderer
//     emits only for a CR that sets spec.logging.perLoggerLevels or selects the
//     json format, and the [oslo_policy] policy_file, which is injected only
//     while spec.policyOverrides is set — are registered unconditionally,
//     because the registry documents "this key is not the user's to set", not
//     "this key is currently rendered".
//
//   - An entry is Reported (honored-but-surfaced through the ExtraConfigHealthy
//     condition) unless honoring the override would already have done the damage
//     by the time the condition surfaces it. The Rejected entries are
//     [keystone_authtoken] password and insecure, auth_strategy in both of its
//     spellings, and the three keys that decide on the TLS of the token cache:
//     [keystone_authtoken] use_oslo_cache and [cache] tls_enabled and
//     tls_cafile. The validating webhook blocks them at admission.

// OwnedConfigKeys is the registry of placement.conf keys the operator owns.
// Reported entries are honored-but-surfaced when overridden in spec.extraConfig;
// the Rejected entries ([keystone_authtoken] password, insecure and
// use_oslo_cache, [cache] tls_enabled and tls_cafile, and both auth_strategy
// spellings) are blocked at admission instead. The [keystone_authtoken] entries
// mirror the map keystoneauth.Section renders, the [cache] entries the one
// cache.OsloSection renders, and [oslo_policy] policy_file mirrors what
// config.InjectOsloPolicyConfig injects.
var OwnedConfigKeys = []config.OwnedKey{
	// [DEFAULT]
	{Section: "DEFAULT", Key: "use_stderr", OwnedBy: "operator-computed"},
	{Section: "DEFAULT", Key: "debug", OwnedBy: "operator-computed"},
	{Section: "DEFAULT", Key: "default_log_levels", OwnedBy: "operator-computed"},
	{Section: "DEFAULT", Key: "log_config_append", OwnedBy: "operator-computed"},

	// [api] — placement reads auth_strategy from its own [api] section rather
	// than from [DEFAULT], where the option is deprecated.
	//
	// Rejected, not Reported: extraConfig has the last word in the merge, so
	// honoring auth_strategy = noauth2 would put the API on the no-auth
	// middleware — every request unauthenticated, with project and role taken
	// from the x-auth-token header, and reachable from outside the cluster when
	// spec.gateway is set. The damage is done the moment the pods load the
	// rendered file, long before the ExtraConfigHealthy condition could report it.
	//
	// [DEFAULT] auth_strategy is placement's deprecated alias for the same option
	// (see the catalog's DEFAULT.deprecated map). oslo.config honors it, and both
	// guards key on the exact (section, key) pair, so the [api] entry alone would
	// leave that spelling open. It is registered here purely to close that path —
	// the operator never renders it.
	{Section: "api", Key: "auth_strategy", Rejected: true, OwnedBy: "operator-computed", Impact: "an override puts the API on the selected auth middleware; noauth2 disables token validation entirely and takes project and role from the x-auth-token header"},
	{Section: "DEFAULT", Key: "auth_strategy", Rejected: true, OwnedBy: "operator-computed", Impact: "the deprecated alias of [api] auth_strategy, still honored by oslo.config, so it disables token validation the same way"},

	// [placement_database] — placement keeps its database options here, not in
	// the [database] section its sibling services use.
	{Section: "placement_database", Key: "connection", OwnedBy: "operator-computed", Impact: "the runtime value comes from the OS_PLACEMENT_DATABASE__CONNECTION env override, so the file override is ignored"},
	{Section: "placement_database", Key: "max_retries", OwnedBy: "operator-computed"},
	{Section: "placement_database", Key: "connection_recycle_time", OwnedBy: "operator-computed"},

	// [keystone_authtoken] — rendered by keystoneauth.Section.
	{Section: "keystone_authtoken", Key: "auth_type", OwnedBy: "operator-computed"},
	{Section: "keystone_authtoken", Key: "auth_url", OwnedBy: "operator-computed"},
	{Section: "keystone_authtoken", Key: "www_authenticate_uri", OwnedBy: "operator-computed"},
	{Section: "keystone_authtoken", Key: "username", OwnedBy: "operator-computed"},
	{Section: "keystone_authtoken", Key: "project_name", OwnedBy: "operator-computed"},
	{Section: "keystone_authtoken", Key: "project_domain_name", OwnedBy: "operator-computed"},
	{Section: "keystone_authtoken", Key: "user_domain_name", OwnedBy: "operator-computed"},
	{Section: "keystone_authtoken", Key: "region_name", OwnedBy: "operator-computed"},
	{Section: "keystone_authtoken", Key: "memcached_servers", OwnedBy: "operator-computed"},
	// http_connect_timeout is Reported, not Rejected: an override is how a
	// deployment whose Keystone legitimately answers slower raises the bound.
	{Section: "keystone_authtoken", Key: "http_connect_timeout", OwnedBy: "operator-computed", Impact: "the bound fails a request whose Keystone stops answering within 43.5 seconds; without it every token validation on an established connection waits out the kernel's retransmission limit, about 15 minutes, and holds the API worker"},
	// password is never emitted by keystoneauth.Section — the middleware reads it
	// from the OS_KEYSTONE_AUTHTOKEN__PASSWORD env override, so a file value is
	// inert at runtime. It is Rejected: the validating webhook blocks an
	// extraConfig override at admission rather than merely reporting it, because
	// rendering it would leak the service password into the namespace-readable
	// ConfigMap before the ExtraConfigHealthy condition could surface it.
	{Section: "keystone_authtoken", Key: "password", Rejected: true, OwnedBy: "spec.serviceUser.secretRef", Impact: "the middleware password is env-injected via OS_KEYSTONE_AUTHTOKEN__PASSWORD; a file override is ignored at runtime and leaks credential material into a namespace-readable ConfigMap"},
	{Section: "keystone_authtoken", Key: "insecure", Rejected: true, OwnedBy: "spec.trustBundleSecretRef", Impact: "true turns off the verification of the Keystone certificate, so any server on the way to it can answer in its place"},
	{Section: "keystone_authtoken", Key: "use_oslo_cache", Rejected: true, OwnedBy: "spec.cache.tls", Impact: "the middleware reaches a Memcached with TLS only through the [cache] section, so false drops the token cache every process shares"},

	// [cache] is rendered only while status.cacheTLS is enabled: the token cache
	// of the middleware then takes its connection from here. The two TLS keys are
	// Rejected, because an override turns off the encryption or the verification
	// of the cache. The renderer drops them from a CR that was stored with them.
	{Section: "cache", Key: "enabled", OwnedBy: "spec.cache", Impact: "with the cache off every request re-validates its token against Keystone"},
	{Section: "cache", Key: "backend", OwnedBy: "spec.cache.backend"},
	{Section: "cache", Key: "memcache_servers", OwnedBy: "spec.cache"},
	{Section: "cache", Key: "socket_timeout", OwnedBy: "operator-computed", Impact: "every request thread waits out the timeout while Memcached does not answer, so a longer one stalls more requests during a Memcached outage"},
	{Section: "cache", Key: "tls_enabled", Rejected: true, OwnedBy: "spec.cache.tls", Impact: "it follows the TLS of the Memcached, so an override either drops the encryption or fails every call to the cache"},
	{Section: "cache", Key: "tls_cafile", Rejected: true, OwnedBy: "spec.cache.tls", Impact: "the operator mounts the CA bundle at this path; another path trusts a certificate authority the cache block does not name"},

	// [oslo_policy]
	{Section: "oslo_policy", Key: "policy_file", OwnedBy: "operator-computed"},
}
