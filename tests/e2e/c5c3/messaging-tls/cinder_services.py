# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Poll the service list of a Cinder every five seconds.

    cinder_services.py <cinder url>

Every line starts with the time in seconds since the epoch and carries the state
Cinder reports for the two services that live on the message bus:

    1798000000 cinder-scheduler=up cinder-volume=up

Cinder reports a service as down when its last report is older than 60 seconds,
so a service that lost the bus shows up here. A poll the API does not answer
says nothing about the services. It prints "<time> no answer: <reason>" and
the next poll follows a second later. After a minute without an answer the line
reads "<time> no answer for a minute", which the suite counts as a failure.
"""

import sys
import time

import yaml
from keystoneauth1 import exceptions, session
from keystoneauth1.identity import v3

with open("/etc/openstack/clouds.yaml") as clouds:
    auth = yaml.safe_load(clouds)["clouds"]["admin"]["auth"]
client = session.Session(auth=v3.ApplicationCredential(
    auth["auth_url"], application_credential_id=auth["application_credential_id"],
    application_credential_secret=auth["application_credential_secret"]))

answered = time.monotonic()
while True:
    now = int(time.time())
    try:
        services = client.get(sys.argv[1] + "/v3/os-services", timeout=10).json()["services"]
    except (exceptions.ClientException, ValueError) as error:
        print("%d no answer: %s" % (now, " ".join(str(error).split())))
        if time.monotonic() - answered > 60:
            print("%d no answer for a minute" % now)
        time.sleep(1)
        continue
    answered = time.monotonic()
    states = []
    for binary in ("cinder-scheduler", "cinder-volume"):
        found = sorted({s["state"] for s in services if s["binary"] == binary})
        states.append("%s=%s" % (binary, "+".join(found) or "missing"))
    print(now, *states)
    time.sleep(5)
