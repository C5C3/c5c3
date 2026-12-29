# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Ping the nova-conductor over the message bus every five seconds.

The script knows the bus from the remote compute contract alone, the way a
nova-compute on a compute cluster does. It reads the configuration mounted from
the contract, whose ca.crt is the only trust anchor for the broker. oslo.config
takes the transport URL from the environment variable OS_DEFAULT__TRANSPORT_URL.

Every line starts with the time in seconds since the epoch:

    1798000000 answer
    1798000005 no answer: MessagingTimeout

A login the broker refuses is no answer either, with the class
MessageDeliveryFailure. A failure oslo.messaging does not report as one of its
own ends the script, for example a missing option.
"""

import time

import oslo_messaging
from nova import baserpc, config, context

CONTRACT = "/etc/nova/compute-config/nova-compute.conf"
INTERVAL_SECONDS = 5
TIMEOUT_SECONDS = 30


def ping(client: baserpc.BaseAPI, admin: context.RequestContext) -> str:
    """Return "answer", or "no answer" with the class of the failure."""
    try:
        client.ping(admin, "remote-compute", timeout=TIMEOUT_SECONDS)
    except oslo_messaging.MessagingException as error:
        return "no answer: " + type(error).__name__
    return "answer"


def main() -> None:
    """Ping the conductor until the pod goes."""
    config.parse_args(["remote-client"], default_config_files=[CONTRACT], configure_db=False)
    client = baserpc.BaseAPI("conductor")
    admin = context.get_admin_context()
    while True:
        print(int(time.time()), ping(client, admin))
        time.sleep(INTERVAL_SECONDS)


if __name__ == "__main__":
    main()
