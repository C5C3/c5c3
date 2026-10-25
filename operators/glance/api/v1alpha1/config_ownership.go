// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import "github.com/c5c3/cobaltcore/internal/common/config"

// The owned-config-key registry below records the glance-api.conf keys the
// operator computes and renders, so the post-merge health guard can reason
// about user overrides from one source of truth.
//
// Two rules govern what belongs here:
//
//   - The registry is static. Conditionally rendered keys — [DEFAULT]
//     default_log_levels / log_config_append, the three [DEFAULT] image_cache_*
//     keys, the [keystone_authtoken] region_name / memcached_servers /
//     use_oslo_cache, the [cache] section, the [DEFAULT] use_keystone_limits and
//     [oslo_limit] keys, and the [oslo_policy] policy_file — are registered
//     unconditionally, because the registry documents "this key is
//     not the user's to set", not "this key is currently rendered". A key the
//     operator owns whenever it renders it stays owned even in the CRs where
//     that render is skipped.
//
//   - An entry is Reported (honored-but-surfaced through the ExtraConfigHealthy
//     condition) unless honoring the override would already have done the damage
//     by the time the condition surfaces it. Those are Rejected, and the
//     validating webhook blocks them at admission: [keystone_authtoken] password,
//     because the service password would land in the namespace-readable
//     ConfigMap; insecure in [keystone_authtoken] and [oslo_limit], because it
//     turns off the check of the Keystone certificate; [keystone_authtoken]
//     use_oslo_cache and [cache] tls_enabled and tls_cafile, because they take
//     the token cache off its TLS connection; the six
//     [import_filtering_opts] keys, because a silently
//     loosened web-download filter is the very thing spec.importFiltering exists
//     to make visible; the three [DEFAULT] image_cache_* keys, because each
//     of them ends in an evicted pod or in database rows nothing reclaims; the
//     four image-import plugin keys, because each one reaches past a
//     guarantee spec.importPlugins makes at admission; and the unified-limits
//     keys ([DEFAULT] use_keystone_limits and the [oslo_limit] keys that pick
//     the credential, the scope and the endpoint), because a wrong value
//     refuses every image create or silently drops the quotas.
//
// A Rejected key the stored object already holds with the same value is carried
// over on update, with a warning (config.CarriedOver). For the unified-limits
// keys that is the way out for a deployment that enabled unified limits by hand
// through extraConfig before spec.keystoneLimits existed. An update that sets
// spec.keystoneLimits carries none of them over (CarriedExtraConfig), because a
// hand-set key would override the section it renders.

// OwnedConfigKeys is the registry of glance-api.conf keys the operator owns.
// Reported entries are honored-but-surfaced when overridden in spec.extraConfig;
// the Rejected entries ([keystone_authtoken] password, insecure and
// use_oslo_cache, [cache] tls_enabled and tls_cafile, the six
// [import_filtering_opts] keys, the three [DEFAULT] image_cache_* keys, the
// four image-import plugin keys, [DEFAULT] use_keystone_limits with the
// [oslo_limit] keys spec.keystoneLimits owns, and [oslo_limit] insecure) are
// blocked at admission instead.
// The entries mirror the defaults map built by operatorDefaults (the
// [keystone_authtoken] keys come from keystoneauth.Section, the [cache] keys
// from cache.OsloSection, the [oslo_limit] keys from keystoneauth.LimitSection)
// plus the oslo_policy policy_file injected by config.InjectOsloPolicyConfig.
var OwnedConfigKeys = []config.OwnedKey{
	// [DEFAULT]
	{Section: "DEFAULT", Key: "enabled_backends", OwnedBy: "operator-computed", Impact: "must agree with the projected backends Secret"},
	{Section: "DEFAULT", Key: "enabled_import_methods", OwnedBy: "operator-computed"},
	{Section: "DEFAULT", Key: "use_stderr", OwnedBy: "operator-computed"},
	{Section: "DEFAULT", Key: "debug", OwnedBy: "operator-computed"},
	{Section: "DEFAULT", Key: "default_log_levels", OwnedBy: "operator-computed"},
	{Section: "DEFAULT", Key: "log_config_append", OwnedBy: "operator-computed"},

	// [DEFAULT] image cache — derived from spec.imageCache. All three are
	// Rejected. Sizing a cache reads like an operational choice, but each of
	// these three overrides converges on damage that is done before
	// ExtraConfigHealthy — an informational condition that never gates Ready —
	// could surface it. image_cache_max_size above the emptyDir bound gives the
	// pruner a mark the cache can never reach, so it prunes nothing and the
	// volume grows until the kubelet evicts the pod. image_cache_dir points the
	// API's cache writes at a different path; the root filesystem is read-only,
	// so that path is another bounded emptyDir and cache growth is spent out of
	// the staging or tasks-work budget instead. image_cache_driver set back to
	// glance's centralized_db writes cache rows into the shared Glance database.
	// Every one of them is expressible through spec.imageCache or is a decision
	// the operator has to keep, so the override buys no reach the typed field
	// lacks.
	{Section: "DEFAULT", Key: "image_cache_dir", Rejected: true, OwnedBy: "spec.imageCache", Impact: "the operator mounts the bounded cache emptyDir at this path; another path is another volume's bound, so the cache is filled out of the staging or tasks-work budget and evicts the pod mid-import"},
	{Section: "DEFAULT", Key: "image_cache_driver", Rejected: true, OwnedBy: "spec.imageCache", Impact: "only sqlite keeps the cache state inside the pod-local volume; centralized_db strands a dead pod's rows in the shared Glance database on every replacement and no db-purge pass reclaims them"},
	{Section: "DEFAULT", Key: "image_cache_max_size", Rejected: true, OwnedBy: "spec.imageCache", Impact: "the operator derives it as 80% of the emptyDir bound, which is what leaves the pruner a target it can reach; a value at or above that bound leaves nothing to prune down to and the volume grows until the kubelet evicts the pod"},

	// [database]
	{Section: "database", Key: "max_retries", OwnedBy: "operator-computed"},
	{Section: "database", Key: "connection_recycle_time", OwnedBy: "operator-computed"},
	{Section: "database", Key: "connection", OwnedBy: "operator-computed", Impact: "the runtime value comes from the OS_DATABASE__CONNECTION env override, so the file override is ignored"},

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
	// password is never emitted by operatorDefaults — keystoneauth.Section
	// deliberately omits it and the middleware reads it from the
	// OS_KEYSTONE_AUTHTOKEN__PASSWORD env override, so a file value is inert at
	// runtime and stays the drift-guard test's "extras" entry (registered but not
	// rendered). It is Rejected: the validating webhook blocks an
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

	// [glance_store]
	{Section: "glance_store", Key: "default_backend", OwnedBy: "operator-computed"},

	// [os_glance_staging_store]
	{Section: "os_glance_staging_store", Key: "filesystem_store_datadir", OwnedBy: "operator-computed"},

	// [os_glance_tasks_store]
	{Section: "os_glance_tasks_store", Key: "filesystem_store_datadir", OwnedBy: "operator-computed"},

	// [paste_deploy]
	{Section: "paste_deploy", Key: "flavor", OwnedBy: "operator-computed"},
	{Section: "paste_deploy", Key: "config_file", OwnedBy: "operator-computed"},

	// [oslo_policy]
	{Section: "oslo_policy", Key: "policy_file", OwnedBy: "operator-computed"},

	// [import_filtering_opts] — derived from spec.importFiltering. All six keys
	// are always rendered (empty values included), so all six are owned, and all
	// six are Rejected. spec.importFiltering expresses every one of them, so an
	// extraConfig override buys no reach the typed field lacks; what it does buy
	// is a way around every gate that makes a loosened filter visible — the three
	// mutual-exclusivity rules, ValidateImportFiltering, the host INI guard, and
	// WarnImportFiltering, the designated signal that a deployment dropped the
	// web-download control. Reporting it after the fact would leave an audit
	// reading spec.importFiltering seeing the restrictive default while the
	// rendered config says otherwise.
	{Section: "import_filtering_opts", Key: "allowed_schemes", Rejected: true, OwnedBy: "spec.importFiltering", Impact: importFilteringOverrideImpact},
	{Section: "import_filtering_opts", Key: "disallowed_schemes", Rejected: true, OwnedBy: "spec.importFiltering", Impact: importFilteringOverrideImpact},
	{Section: "import_filtering_opts", Key: "allowed_hosts", Rejected: true, OwnedBy: "spec.importFiltering", Impact: importFilteringOverrideImpact},
	{Section: "import_filtering_opts", Key: "disallowed_hosts", Rejected: true, OwnedBy: "spec.importFiltering", Impact: importFilteringOverrideImpact},
	{Section: "import_filtering_opts", Key: "allowed_ports", Rejected: true, OwnedBy: "spec.importFiltering", Impact: importFilteringOverrideImpact},
	{Section: "import_filtering_opts", Key: "disallowed_ports", Rejected: true, OwnedBy: "spec.importFiltering", Impact: importFilteringOverrideImpact},

	// Image-import plugins — derived from spec.importPlugins. All four are
	// Rejected, for the reason the import_filtering_opts entries are: the typed
	// field expresses every one of them, so an extraConfig override buys no reach
	// it lacks, only a way past the guarantees it makes at admission. An
	// image_import_plugins list written by hand can order conversion ahead of
	// decompression, which converts the archive instead of the disk image inside
	// it; an output_format written by hand escapes the enum and fails on every
	// import instead of at admission; and an inject / ignore_user_roles written
	// by hand escapes the property-name rules that keep a pair inside the oslo
	// Dict syntax, so a stray colon or comma silently injects a property nobody
	// wrote. Reporting any of them after the fact would leave an audit reading
	// spec.importPlugins seeing one pipeline while the rendered config runs
	// another.
	{Section: "image_import_opts", Key: "image_import_plugins", Rejected: true, OwnedBy: "spec.importPlugins", Impact: importPluginsOverrideImpact},
	{Section: "image_conversion", Key: "output_format", Rejected: true, OwnedBy: "spec.importPlugins", Impact: importPluginsOverrideImpact},
	{Section: "inject_metadata_properties", Key: "inject", Rejected: true, OwnedBy: "spec.importPlugins", Impact: importPluginsOverrideImpact},
	{Section: "inject_metadata_properties", Key: "ignore_user_roles", Rejected: true, OwnedBy: "spec.importPlugins", Impact: importPluginsOverrideImpact},

	// Keystone unified limits — derived from spec.keystoneLimits, rendered by
	// keystoneauth.LimitSection. All of them are Rejected: each override does
	// its damage on the next image request, before ExtraConfigHealthy could
	// surface it. use_keystone_limits turned on without the registered limits
	// makes oslo.limit count every resource as limit 0, and turned off it drops
	// the quotas the platform set; a wrong [oslo_limit] auth or endpoint option
	// fails the Keystone lookup every quota check makes, which glance answers
	// with 500. password is never rendered: it is env-injected, so it stays the
	// drift guard's "extras" entry, as [keystone_authtoken] password does.
	//
	// The fifteen entries after password are not rendered either, but each one
	// overrides what the operator renders: keystoneauth refuses a project,
	// domain or trust scope next to system_scope, user_id, user_domain_id,
	// default_domain_id (the password plugin's fallback for user_domain_id,
	// which wins over the rendered user_domain_name) and the deprecated
	// user_name log in as another user, and endpoint_id or
	// endpoint_service_name replace the endpoint lookup, so oslo.limit reads
	// another endpoint's limits or none. They are drift-guard extras too.
	// [oslo_limit] keys that pick none of these (cafile and the other session
	// options) stay settable through extraConfig. Two session options are not
	// spec.keystoneLimits' own: timeout is Reported, because an override is how a
	// deployment raises the bound, and insecure is Rejected like every option that
	// turns off the check of a server certificate.
	{Section: "DEFAULT", Key: "use_keystone_limits", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: "turned on without the four registered limits it refuses every image create with 413; turned off it silently drops the quotas"},
	{Section: "oslo_limit", Key: "auth_type", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "auth_url", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "username", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "user_domain_name", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "system_scope", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "endpoint_service_type", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "endpoint_interface", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "endpoint_override", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "endpoint_region_name", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "password", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: "the password is env-injected through OS_OSLO_LIMIT__PASSWORD; a file value is ignored at runtime and leaks the credential into the namespace-readable ConfigMap"},
	{Section: "oslo_limit", Key: "project_id", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "project_name", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "project_domain_id", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "project_domain_name", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "tenant_id", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "tenant_name", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "domain_id", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "domain_name", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "trust_id", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "user_id", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "user_domain_id", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "default_domain_id", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "user_name", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "endpoint_id", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "endpoint_service_name", Rejected: true, OwnedBy: keystoneLimitsOwner, Impact: keystoneLimitsOverrideImpact},
	{Section: "oslo_limit", Key: "timeout", OwnedBy: "operator-computed", Impact: "the bound turns a Keystone that stops answering into a failed call after 60 seconds per attempt; without it the limit lookup of an image create, upload or import on an established connection waits out the kernel's retransmission limit, about 15 minutes, and holds the worker that sent it"},
	{Section: "oslo_limit", Key: "insecure", Rejected: true, OwnedBy: "spec.trustBundleSecretRef", Impact: "true turns off the verification of the Keystone certificate, so any server on the way to it can answer in its place"},
}

// keystoneLimitsOwner is the field that owns the unified-limits keys. The registry
// names it in OwnedBy, and CarriedExtraConfig selects the keys by it.
const keystoneLimitsOwner = "spec.keystoneLimits"

// keystoneLimitsOverrideImpact is the shared consequence note for the Rejected
// [oslo_limit] auth, scope and endpoint keys, rendered into the admission error.
const keystoneLimitsOverrideImpact = "a wrong value fails every quota check, and every image create answers 500"

// importFilteringOverrideImpact is the shared consequence note for the six
// Rejected [import_filtering_opts] keys, rendered into the admission error.
const importFilteringOverrideImpact = "the web-download URI filter is platform security policy; setting it " +
	"through extraConfig bypasses the exclusivity rules, the host INI guard, and the admission warning that " +
	"flags a loosened filter"

// importPluginsOverrideImpact is the shared consequence note for the four
// Rejected image-import plugin keys, rendered into the admission error.
const importPluginsOverrideImpact = "the image-import plugin pipeline is expressed by spec.importPlugins; " +
	"setting it through extraConfig bypasses the fixed decompression-before-conversion order, the " +
	"output-format enum, and the property-name rules that keep an injected pair inside the oslo Dict syntax"
