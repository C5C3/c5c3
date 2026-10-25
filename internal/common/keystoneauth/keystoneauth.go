// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package keystoneauth renders the [keystone_authtoken] and [service_user]
// sections of an OpenStack service's oslo.config INI file, the client sections
// it calls other services through, such as [placement], and the [oslo_limit]
// section it reads Keystone unified limits with, together with the passwords
// the service account authenticates with. Every OpenStack service
// other than Keystone validates incoming API tokens through
// [keystone_authtoken]; services that call other services on a user's behalf
// additionally send their own token from [service_user] and authenticate each
// call from the client section of the service called. The operator renders the
// non-secret options into the service's shared ConfigMap and injects the
// passwords separately through oslo.config's OS_<GROUP>__<OPTION> env override
// so the secrets never land in the ConfigMap.
//
// Every section the package renders carries a request bound: the token
// middleware gets ValidationTimeoutSeconds and every outgoing session
// ClientTimeoutSeconds. Without one, a request whose peer stops answering on an
// established connection waits out the kernel's retransmission limit
// (tcp_retries2 = 15, about 15.6 minutes) and holds the worker that sent it.
package keystoneauth

import (
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// PasswordEnvVarName is the oslo.config env override key for
// [keystone_authtoken].password. The OS_<GROUP>__<OPTION> form wins over the
// ConfigMap value at runtime, so service containers read the service-account
// password from a Secret via PasswordEnvVar instead of from the rendered
// ConfigMap, keeping the secret out of the config.
const PasswordEnvVarName = "OS_KEYSTONE_AUTHTOKEN__PASSWORD" //nolint:gosec // G101 false positive: env var name, not a credential.

// ValidationTimeoutSeconds is [keystone_authtoken] http_connect_timeout, the
// bound of each request the token middleware sends to Keystone. keystonemiddleware
// sets no default, so without it a validation against a Keystone that stops
// answering waits out the kernel's retransmission limit. keystonemiddleware
// retries a timed-out request three times (http_request_max_retries) with delays
// of 0.5, 1 and 2 seconds, so a validation fails within 4 x 10 + 3.5 = 43.5
// seconds. keystonemiddleware 12.0.0 does not turn that last ConnectTimeout into
// its 503: the exception leaves the middleware, and the service's own error
// handling answers the request, a 500 behind a fault-wrapping middleware or a
// connection closed without a response where none sits in the pipeline
// (Barbican). The cost is that a Keystone slower than 10 seconds sees a
// validation up to four times. Cinder's quota project lookup reads the same
// option for its own Keystone session. A deployment raises the bound through
// spec.extraConfig.
const ValidationTimeoutSeconds = 10

// ClientTimeoutSeconds is the timeout option of every client section, of
// [service_user] and of [oslo_limit]. keystoneauth passes it to every request of the session as
// both the connect and the read timeout, turns a timeout into ConnectTimeout,
// and retries it as often as the caller's connect_retries allow. So where the
// caller passes retries (nova's [neutron] and [cinder], neutron's [nova]), a
// request the peer is still working on after 60 seconds is sent again, a POST
// included, and a legitimate call longer than 60 seconds fails. A deployment
// with such calls raises the bound through spec.extraConfig.
const ClientTimeoutSeconds = 60

// SectionParams carries the non-secret options a service operator renders into
// [keystone_authtoken], [service_user] and its client sections: the three share
// one service account. The password is deliberately absent: it is delivered
// exclusively through the env overrides (PasswordEnvVar,
// ServiceUserPasswordEnvVar, ClientPasswordEnvVar) so it never lands in the
// rendered ConfigMap.
type SectionParams struct {
	// AuthURL is the Keystone identity endpoint the middleware validates tokens
	// against (the auth_url option).
	AuthURL string
	// WWWAuthenticateURI is the public identity endpoint advertised to clients
	// in 401 responses (the www_authenticate_uri option); it may differ from
	// AuthURL when the internal and public endpoints diverge.
	WWWAuthenticateURI string
	// Username is the service account the middleware authenticates as.
	Username string
	// ProjectName is the project the service account authenticates within.
	ProjectName string
	// UserDomainName is the domain owning the service-account user.
	UserDomainName string
	// ProjectDomainName is the domain owning the service project.
	ProjectDomainName string
	// RegionName is the Keystone region the middleware targets. It is optional:
	// when empty the region_name option is omitted and oslo.config keeps its
	// compiled-in default.
	RegionName string
	// MemcachedServers is the comma-joined memcached server list the middleware
	// caches validated tokens in, already joined by the caller. It is optional:
	// when empty the memcached_servers option is omitted.
	MemcachedServers string
	// UseOsloCache makes the middleware cache validated tokens in the oslo.cache
	// region that the [cache] section of the same file describes. That region can
	// speak TLS and the middleware's own client cannot, so Section leaves
	// memcached_servers out. An image whose keystonemiddleware does not know the
	// option ignores it and caches in the process.
	UseOsloCache bool
}

// Section returns the key/value map for the [keystone_authtoken] INI section.
// auth_type is fixed to "password" and http_connect_timeout to
// ValidationTimeoutSeconds; the remaining always-present keys are taken from p.
// The optional region_name and memcached_servers keys are emitted only
// when their SectionParams fields are non-empty, so an unset field falls back to
// oslo.config's compiled-in default rather than an empty override. With
// p.UseOsloCache the map holds use_oslo_cache in place of memcached_servers.
//
// The map never contains a password key: the password arrives exclusively
// through the PasswordEnvVar env override, keeping the secret out of the
// rendered ConfigMap.
func Section(p SectionParams) map[string]string {
	section := map[string]string{
		"auth_type":            "password",
		"auth_url":             p.AuthURL,
		"www_authenticate_uri": p.WWWAuthenticateURI,
		"username":             p.Username,
		"project_name":         p.ProjectName,
		"user_domain_name":     p.UserDomainName,
		"project_domain_name":  p.ProjectDomainName,
		"http_connect_timeout": strconv.Itoa(ValidationTimeoutSeconds),
	}
	if p.RegionName != "" {
		section["region_name"] = p.RegionName
	}
	switch {
	case p.UseOsloCache:
		section["use_oslo_cache"] = "true"
	case p.MemcachedServers != "":
		section["memcached_servers"] = p.MemcachedServers
	}
	return section
}

// PasswordEnvVar returns the EnvVar that overrides [keystone_authtoken].password
// by sourcing the value from key within the named Secret. Every pod-spec builder
// that renders a [keystone_authtoken] section uses this helper so the override
// key and the Secret wiring stay in one place and the password is never written
// to the ConfigMap.
func PasswordEnvVar(secretName, key string) corev1.EnvVar {
	return ClientPasswordEnvVar("keystone_authtoken", secretName, key)
}

// ServiceUserPasswordEnvVarName is the oslo.config env override key for
// [service_user].password. Like PasswordEnvVarName it wins over the ConfigMap
// value at runtime, so the service reads its own service-account password from
// a Secret via ServiceUserPasswordEnvVar rather than from the rendered
// ConfigMap.
const ServiceUserPasswordEnvVarName = "OS_SERVICE_USER__PASSWORD" //nolint:gosec // G101 false positive: env var name, not a credential.

// ServiceUserSection returns the key/value map for the [service_user] INI
// section. The section makes the service send a token of its own alongside the
// token of the user whose request it is serving, which the receiving service
// needs to accept a long-running request whose user token has since expired
// (Cinder calling Glance or Barbican, for example). send_service_user_token is
// fixed to "true", auth_type to "password" and timeout to ClientTimeoutSeconds;
// the credentials are taken from p and are the same service account
// [keystone_authtoken] uses. region_name is emitted only when p.RegionName is
// non-empty, so an unset field falls back to oslo.config's compiled-in default
// rather than an empty override.
//
// The map never contains a password key: the password arrives exclusively
// through the ServiceUserPasswordEnvVar env override, keeping the secret out of
// the rendered ConfigMap. Unlike Section, the map carries neither
// www_authenticate_uri nor memcached_servers: both belong to the token
// middleware, not to the outgoing service token.
func ServiceUserSection(p SectionParams) map[string]string {
	section := ClientSection(p)
	section["send_service_user_token"] = "true"
	return section
}

// ServiceUserPasswordEnvVar returns the EnvVar that overrides
// [service_user].password by sourcing the value from key within the named
// Secret. Every pod-spec builder that renders a [service_user] section uses this
// helper so the override key and the Secret wiring stay in one place and the
// password is never written to the ConfigMap.
func ServiceUserPasswordEnvVar(secretName, key string) corev1.EnvVar {
	return ClientPasswordEnvVar("service_user", secretName, key)
}

// ClientSection returns the key/value map for the INI section a service renders
// to talk to another service as a client, such as [placement], [neutron] or
// [cinder]. auth_type is fixed to "password" and timeout to
// ClientTimeoutSeconds; the remaining always-present keys are taken from p.
// region_name is emitted only when p.RegionName is non-empty, so an unset field
// falls back to oslo.config's compiled-in default rather than an empty override.
//
// The map never contains a password key: the password stays env-injected
// through ClientPasswordEnvVar, which oslo.config reads from the
// OS_<SECTION>__<OPTION> override, so the secret never lands in the rendered
// ConfigMap. Unlike Section and ServiceUserSection, the map carries none of
// www_authenticate_uri, memcached_servers and send_service_user_token: those
// options belong to the token middleware and to the outgoing service token, not
// to an outgoing client call.
func ClientSection(p SectionParams) map[string]string {
	section := map[string]string{
		"auth_type":           "password",
		"auth_url":            p.AuthURL,
		"username":            p.Username,
		"project_name":        p.ProjectName,
		"user_domain_name":    p.UserDomainName,
		"project_domain_name": p.ProjectDomainName,
		"timeout":             strconv.Itoa(ClientTimeoutSeconds),
	}
	if p.RegionName != "" {
		section["region_name"] = p.RegionName
	}
	return section
}

// ClientPasswordEnvVar returns the EnvVar that overrides the password option of
// the client section named by section, sourcing the value from key within the
// named Secret. The name follows oslo.config's OS_<SECTION>__<OPTION> override
// form, so section "placement" yields OS_PLACEMENT__PASSWORD. Every pod-spec
// builder that renders a client section uses this helper so the password stays
// env-injected and is never written to the ConfigMap, with one env var per
// client section it renders. PasswordEnvVar and ServiceUserPasswordEnvVar are
// this helper for the [keystone_authtoken] and [service_user] sections.
func ClientPasswordEnvVar(section, secretName, key string) corev1.EnvVar {
	return corev1.EnvVar{
		Name: "OS_" + strings.ToUpper(section) + "__PASSWORD",
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: secretName,
				},
				Key: key,
			},
		},
	}
}

// LimitPasswordEnvVarName is the oslo.config env override for [oslo_limit] password.
const LimitPasswordEnvVarName = "OS_OSLO_LIMIT__PASSWORD" //nolint:gosec // G101 false positive: env var name, not a credential.

// LimitSection returns the [oslo_limit] section oslo.limit authenticates with:
// the service account, system-scoped, discovering the service's own endpoint by
// type on the internal interface in p.RegionName. endpoint_override pins the
// SDK's identity calls to AuthURL with its /v3 path, the Keystone URL the
// service's pods reach. timeout is fixed to ClientTimeoutSeconds.
//
// The token is system-scoped because oslo.limit looks the endpoint up through
// GET /v3/services and GET /v3/endpoints, which Keystone allows a service
// account only as admin or as reader on the system. Reading the limits needs no
// system scope: since 29.0.0 Keystone lists every project's limits to a token
// with the admin or service role in any scope, and a service account holds
// service. keystoneauth refuses a project scope together with a system scope,
// so the map carries neither project_name nor project_domain_name. It carries
// no region_name either: the endpoint_override replaces the catalog lookup that
// option would steer. endpoint_region_name is emitted only when p.RegionName is
// non-empty; without it oslo.limit matches the service's endpoints of every
// region. The password arrives through LimitPasswordEnvVar, never through the
// map.
func LimitSection(p SectionParams, serviceType string) map[string]string {
	override := strings.TrimRight(p.AuthURL, "/")
	if !strings.HasSuffix(override, "/v3") {
		override += "/v3"
	}
	section := map[string]string{
		"auth_type":             "password",
		"auth_url":              p.AuthURL,
		"username":              p.Username,
		"user_domain_name":      p.UserDomainName,
		"system_scope":          "all",
		"endpoint_service_type": serviceType,
		"endpoint_interface":    "internal",
		"endpoint_override":     override,
		"timeout":               strconv.Itoa(ClientTimeoutSeconds),
	}
	if p.RegionName != "" {
		section["endpoint_region_name"] = p.RegionName
	}
	return section
}

// LimitPasswordEnvVar returns the EnvVar that overrides [oslo_limit] password
// by sourcing the value from key within the named Secret, so the service
// account's password never lands in the rendered ConfigMap.
func LimitPasswordEnvVar(secretName, key string) corev1.EnvVar {
	return ClientPasswordEnvVar("oslo_limit", secretName, key)
}
