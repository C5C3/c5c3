# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Call an HTTPS URL with the three clients of the keystone image.

docs/guides/add-a-private-ca-to-a-service-image.md and the suite beside this
file run it in the keystone container:

    kubectl exec -n openstack deploy/controlplane-keystone -c keystone -- \\
        python -c "$(cat clients.py)" https://private-ca-endpoint.openstack.svc/

urllib reads the system bundle; requests, and keystoneauth1 through it, read
the cacert.pem of certifi. Each client prints one line: its name and the
HTTP status, or its name, "refused:" and the reason. The reason of a failed
certificate check is the text OpenSSL gives, such as "unable to get local
issuer certificate"; any other failure prints the exception. Every
exception is caught on purpose, so that one client's failure does not hide
the other two, and it still sets the exit status.

Exit codes: 0 when every client got an answer, 1 when one was refused.
"""

# region clients
import re
import sys
import urllib.request

import requests
from keystoneauth1 import session

url = sys.argv[1]
clients = {
    "urllib": lambda: urllib.request.urlopen(url, timeout=10).status,
    "requests": lambda: requests.get(url, timeout=10).status_code,
    "keystoneauth1": lambda: session.Session().get(url, authenticated=False, timeout=10).status_code,
}
failed = False
for name, call in clients.items():
    try:
        print(name, call())
    except Exception as exc:
        failed = True
        verify = re.search(r"certificate verify failed: (.+?) \(_ssl", str(exc))
        print(name, "refused:", verify.group(1) if verify else exc)
sys.exit(failed)
# endregion clients
