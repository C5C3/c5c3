# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Publish to the vhost of a RabbitMQVhost order, or read the messages back.

    bus_client.py publish      one numbered message a second, until the pod goes
    bus_client.py read <n>     fail unless the queue holds the messages 1 to n

Both modes take the address, the user and the password from the delivered
Secret, mounted at /etc/bus. `publish` reads it once and keeps that address, as
a consumer does that nobody restarts. It holds one connection and waits for the
broker to confirm every message. When the connection breaks it connects again
and repeats the message, so a restarted node costs a delay and no message. A
message without a confirmation 30 seconds after its first attempt has failed.
The queue is durable and has a copy on every node (a quorum queue), so what the
broker confirmed is still there after all nodes restarted together.

`publish` prints the counters after every message:

    confirmed <n> failed <m> longest <seconds>

`read` connects with TLS when the port is 5671. It verifies the broker with the
delivered ca.crt and the delivered host name.
"""

import ssl
import sys
import time

import amqp

QUEUE = "walk"
FAILED_AFTER = 30


def delivered(key):
    with open("/etc/bus/" + key) as value:
        return value.read()


def connect():
    host, port = delivered_address
    tls = False
    if port == "5671":
        tls = {"ca_certs": "/etc/bus/ca.crt", "cert_reqs": ssl.CERT_REQUIRED, "server_hostname": host}
    connection = amqp.Connection(
        host="%s:%s" % (host, port), userid=username, password=password, virtual_host=vhost, ssl=tls,
        connect_timeout=5, read_timeout=10, write_timeout=10, confirm_publish=True)
    connection.connect()
    channel = connection.channel()
    channel.queue_declare(QUEUE, durable=True, auto_delete=False, arguments={"x-queue-type": "quorum"})
    return connection, channel


def publish():
    connection = channel = None
    confirmed = failed = number = 0
    longest = 0.0
    while True:
        number += 1
        first = time.monotonic()
        while True:
            try:
                if channel is None:
                    connection, channel = connect()
                channel.basic_publish(
                    amqp.Message(str(number), delivery_mode=2), routing_key=QUEUE, mandatory=True, confirm_timeout=10)
                confirmed += 1
                break
            except (OSError, amqp.AMQPError, amqp.exceptions.MessageNacked) as error:
                waited = time.monotonic() - first
                print("message %d after %.1f s: %s: %s" % (number, waited, type(error).__name__, error))
                try:
                    if connection is not None:
                        connection.collect()
                finally:
                    connection = channel = None
                if waited > FAILED_AFTER:
                    failed += 1
                    print("message %d has failed" % number)
                    break
                time.sleep(0.5)
        waited = time.monotonic() - first
        if waited > FAILED_AFTER and channel is not None:
            failed += 1
            print("message %d was confirmed after %.1f s, which is too late" % (number, waited))
        longest = max(longest, waited)
        print("confirmed %d failed %d longest %.1f" % (confirmed, failed, longest))
        time.sleep(max(0.0, 1 - waited))


def read(last):
    connection, channel = connect()
    found = set()
    while True:
        message = channel.basic_get(QUEUE, no_ack=True)
        if message is None:
            break
        found.add(int(message.body))
    connection.close()
    missing = sorted(set(range(1, last + 1)) - found)
    if missing:
        sys.exit("%d of the messages 1 to %d are gone: %s" % (len(missing), last, missing[:20]))
    print("OK: the messages 1 to %d are in the queue, read on port %s" % (last, delivered_address[1]))


delivered_address = (delivered("host"), delivered("port"))
username, password, vhost = delivered("username"), delivered("password"), delivered("vhost")
if sys.argv[1] == "publish":
    print("publishing to %s:%s" % delivered_address)
    publish()
else:
    read(int(sys.argv[2]))
