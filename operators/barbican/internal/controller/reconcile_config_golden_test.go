// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Byte-identity pin for the barbican.conf the config step renders for a cache in
// clear text. The golden is the full file, so a changed key, a dropped default or
// a reordered section surfaces here as a diff instead of as a Secret rotation
// that rolls every Barbican Deployment on an operator upgrade.
package controller

import (
	"testing"

	. "github.com/onsi/gomega"
)

// pinBarbicanConfGolden is the barbican.conf of the testBarbican fixture with one
// OpenBao store.
const pinBarbicanConfGolden = `[DEFAULT]
db_auto_create = false
host_href = http://test-barbican.openstack.svc.cluster.local:9311

[database]
connection = mysql+pymysql://placeholder
connection_recycle_time = 600
max_retries = -1

[keystone_authtoken]
auth_type = password
auth_url = http://keystone.openstack.svc:5000
http_connect_timeout = 10
memcached_servers = mc:11211
project_domain_name = Default
project_name = service
user_domain_name = Default
username = barbican
www_authenticate_uri = http://keystone.openstack.svc:5000

[oslo_policy]
enforce_new_defaults = true

[queue]
enable = false

[secretstore]
enable_multiple_secret_stores = true
stores_lookup_suffix = primary

[secretstore:primary]
global_default = True
secret_store_plugin = vault_plugin

[vault_plugin]
approle_role_id = role-id-value
kv_mountpoint = barbican
timeout = 30
use_ssl = true
vault_url = https://openbao-instance.openstack.svc:8200
`

func TestPinBarbicanConf(t *testing.T) {
	g := NewGomegaWithT(t)

	data, err := renderBarbicanConfig(testBarbican(), validProjection(), "mc:11211", "", "http")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(string(data[barbicanConfDataKey])).To(Equal(pinBarbicanConfGolden))
}
