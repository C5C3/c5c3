// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Byte-identity pin for the glance-api.conf the config step renders for a cache in
// clear text. The golden is the full file, so a changed key, a dropped default or
// a reordered section surfaces here as a diff instead of as a ConfigMap rotation
// that rolls every Glance Deployment on an operator upgrade.
package controller

import (
	"testing"

	. "github.com/onsi/gomega"
)

// pinGlanceConfGolden is the glance-api.conf of the glanceForConfig fixture with
// one S3 backend.
const pinGlanceConfGolden = `[DEFAULT]
debug = false
enabled_backends = store:s3
enabled_import_methods = [web-download,copy-image]
use_stderr = true

[database]
connection = mysql+pymysql://placeholder
connection_recycle_time = 600
max_retries = -1

[glance_store]
default_backend = store

[image_import_opts]
image_import_plugins = []

[import_filtering_opts]
allowed_hosts = []
allowed_ports = [443]
allowed_schemes = [https]
disallowed_hosts = [localhost,127.0.0.1,0.0.0.0,::1,169.254.169.254,kubernetes,kubernetes.default,kubernetes.default.svc,kubernetes.default.svc.cluster.local]
disallowed_ports = []
disallowed_schemes = []

[keystone_authtoken]
auth_type = password
auth_url = http://keystone.default.svc:5000
http_connect_timeout = 10
memcached_servers = mc:11211
project_domain_name = Default
project_name = service
region_name = RegionOne
user_domain_name = Default
username = glance
www_authenticate_uri = http://keystone.default.svc:5000

[os_glance_staging_store]
filesystem_store_datadir = /var/lib/glance/staging

[os_glance_tasks_store]
filesystem_store_datadir = /var/lib/glance/tasks-work

[paste_deploy]
config_file = /etc/glance/glance-api.conf.d/glance-api-paste.ini
flavor = keystone
`

func TestPinGlanceConf(t *testing.T) {
	g := NewGomegaWithT(t)

	data, err := renderGlanceConfig(glanceForConfig(), validProjection(), "mc:11211", "")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(data["glance-api.conf"]).To(Equal(pinGlanceConfGolden))
}
