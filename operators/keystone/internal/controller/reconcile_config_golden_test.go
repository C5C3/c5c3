// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Byte-identity pin for the keystone.conf reconcileConfig renders for a cache in
// clear text. The golden is the full file, so a changed key, a dropped default or
// a reordered section surfaces here as a diff instead of as a ConfigMap rotation
// that rolls every Keystone Deployment on an operator upgrade.
package controller

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
)

// pinKeystoneConfGolden is the keystone.conf of the testKeystone fixture.
const pinKeystoneConfGolden = `[DEFAULT]
debug = false
keystone_group = 
keystone_user = 
use_stderr = true

[application_credential]
cache_time = 60

[cache]
backend = dogpile.cache.pymemcache
enabled = true
memcache_servers = mc:11211
socket_timeout = 0.25

[catalog]
cache_time = 60

[credential]
key_repository = /etc/keystone/credential-keys
max_active_keys = 3

[database]
connection = mysql+pymysql://placeholder
connection_recycle_time = 600
max_retries = -1

[fernet_tokens]
key_repository = /etc/keystone/fernet-keys
max_active_keys = 3

[identity]
cache_time = 60
default_domain_id = default

[memcache]
servers = mc:11211

[oslo_middleware]
enable_proxy_headers_parsing = true

[oslo_policy]
enforce_new_defaults = true
enforce_scope = true

[paste_deploy]
config_file = /etc/keystone/keystone.conf.d/api-paste.ini

[resource]
cache_time = 60

[token]
provider = fernet
`

func TestPinKeystoneConf(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := testKeystone()
	r := newTestReconciler(ks)

	name, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	cm, err := getCreatedConfigMap(context.Background(), r.Client, ks.Namespace, name)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cm.Data["keystone.conf"]).To(Equal(pinKeystoneConfGolden))
}
