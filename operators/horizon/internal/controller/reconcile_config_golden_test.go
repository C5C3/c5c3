// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Byte-identity pin for the local_settings.py the config step renders for a cache
// in clear text. The golden is the full file, so a changed or a dropped setting
// surfaces here as a diff instead of as a ConfigMap rotation that rolls every
// Horizon Deployment on an operator upgrade.
package controller

import (
	"testing"

	. "github.com/onsi/gomega"
)

// pinLocalSettingsGolden is the local_settings.py of the testHorizon fixture.
const pinLocalSettingsGolden = `import os

# Rendered by the horizon-operator; edits are overwritten on the next reconcile.
# SECRET_KEY is injected via the pod environment (spec.secretKeyRef) so the
# key material never enters this ConfigMap.
SECRET_KEY = os.environ["HORIZON_SECRET_KEY"]

ALLOWED_HOSTS = ["localhost", "test-horizon", "test-horizon.default", "test-horizon.default.svc", "test-horizon.default.svc.cluster.local"]
CACHES = {"default": {"BACKEND": "django.core.cache.backends.memcached.PyMemcacheCache", "KEY_PREFIX": "horizon-e3b48cc65c6f", "LOCATION": ["memcached:11211"], "OPTIONS": {"connect_timeout": 1, "ignore_exc": True, "timeout": 1}}, "template_fragments": {"BACKEND": "django.core.cache.backends.locmem.LocMemCache"}}
COMPRESS_OFFLINE = True
DEBUG = False
LOGGING = {"disable_existing_loggers": False, "filters": {"require_debug_false": {"()": "django.utils.log.RequireDebugFalse"}}, "formatters": {"text": {"datefmt": "%Y-%m-%d %H:%M:%S", "format": "%(asctime)s.%(msecs)03d %(process)d %(levelname)s %(name)s [-] %(message)s"}}, "handlers": {"console": {"class": "logging.StreamHandler", "formatter": "text", "stream": "ext://sys.stderr"}, "mail_admins": {"class": "django.utils.log.AdminEmailHandler", "filters": ["require_debug_false"], "level": "ERROR"}}, "loggers": {"django": {"handlers": ["mail_admins"], "level": "INFO"}}, "root": {"handlers": ["console"], "level": "INFO"}, "version": 1}
OPENSTACK_ENDPOINT_TYPE = "internalURL"
OPENSTACK_KEYSTONE_URL = "http://keystone.default.svc.cluster.local:5000/v3"
OPENSTACK_REQUEST_TIMEOUT = 30
SESSION_ENGINE = "django.contrib.sessions.backends.signed_cookies"
STATIC_ROOT = "/var/lib/openstack/horizon-static"
WEBROOT = "/"
`

func TestPinLocalSettings(t *testing.T) {
	g := NewGomegaWithT(t)

	got, err := renderLocalSettings(testHorizon(), "memcached:11211")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got).To(Equal(pinLocalSettingsGolden))
}
