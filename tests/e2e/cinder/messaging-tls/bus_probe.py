# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Send an RPC message as a Cinder service does, to two addresses of one broker.

    kubectl exec -i <scheduler pod> -- python - <pod address> <bus_probe.py

The probe reads the configuration and the transport URL of the pod it runs in,
so oslo.messaging connects with the TLS settings the operator rendered. The
first message goes to the host of the URL and has to be sent. The second goes
to the same broker by the address of its pod, which its certificate does not
carry, and has to fail with a certificate verification error.
"""

import sys

import oslo_messaging
from oslo_config import cfg

# The global configuration, as in Cinder: oslo.messaging registers options of its
# own there.
conf = cfg.CONF
conf(["--config-dir", "/etc/cinder/cinder.conf.d"], project="cinder")
url = oslo_messaging.TransportURL.parse(conf)


def send(hostname):
    url.hosts[0].hostname = hostname
    transport = oslo_messaging.get_rpc_transport(conf, url=url)
    target = oslo_messaging.Target(topic="messaging-tls-probe")
    oslo_messaging.get_rpc_client(transport, target, retry=1).cast({}, "probe")


name = url.hosts[0].hostname
send(name)
print("SENT-BY-NAME " + name)
try:
    send(sys.argv[1])
except Exception as error:
    print("REFUSED %s: %s" % (sys.argv[1], error))
    if "certificate verify failed" not in str(error):
        sys.exit("that is no verification error")
    print("ADDRESS-NOT-VERIFIED")
else:
    sys.exit("oslo.messaging accepted the certificate for the address " + sys.argv[1])
