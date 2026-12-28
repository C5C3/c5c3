# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Use the APIs of a ControlPlane while its listeners move between HTTP and HTTPS.

    api_client.py catalog
    api_client.py gateway <address> <host name>
    api_client.py latency <host>:<port>

Every mode signs in with the cloud "admin" of /etc/openstack/clouds.yaml and
trusts the CA certificates beside it, under the key cacert (k-orc-clouds-yaml) or
ca.crt (the Secret of an order), once they are there.

catalog reads its document again and signs in once a second. It also holds one
session, a token with the catalog that came with it, and asks Placement for the
resource providers and Keystone for the token at the internal addresses of that
catalog. A session lives 240 seconds, so it uses addresses that are up to four
minutes old. Each new set of addresses is printed as

    CATALOG identity=<url> ... placement=<url> ...

gateway sends the sign-in and the token check to a Gateway at <address>, port 80,
under the host name of its route. It counts from the first answer on, because Envoy
gets a new route a moment after the Gateway is ready.

Both run until they are deleted. A request that fails, or that gets another status
than the expected one, prints "FAIL <seconds since the epoch> <request>: <reason>".
The line "requests <n> failures <m>" follows every ten seconds.

latency sends 100 sign-ins and 100 token checks over HTTP and as many over HTTPS,
in turns, and prints the median of each as "LATENCY <request> <scheme> p50 <ms>".
"""

import http.client
import json
import os
import ssl
import statistics
import sys
import time
import urllib.request

import yaml

DOCUMENT = os.environ.get("API_CLIENT_DOCUMENT", "/etc/openstack")
REPORT_SECONDS = float(os.environ.get("API_CLIENT_REPORT_SECONDS", "10"))
SESSION_SECONDS = 240
TIMEOUT = 15


def read_document():
    """The auth section of the cloud, and a TLS context for its CA certificates."""
    with open(os.path.join(DOCUMENT, "clouds.yaml")) as clouds:
        auth = yaml.safe_load(clouds)["clouds"]["admin"]["auth"]
    trust = ssl.create_default_context()
    for key in ("cacert", "ca.crt"):
        path = os.path.join(DOCUMENT, key)
        if os.path.exists(path):
            trust.load_verify_locations(cafile=path)
    return auth, trust


def sign_in_body(auth):
    if "application_credential_id" in auth:
        identity = {"methods": ["application_credential"], "application_credential": {
            "id": auth["application_credential_id"],
            "secret": auth["application_credential_secret"]}}
    else:
        identity = {"methods": ["password"], "password": {"user": {
            "name": auth["username"], "password": auth["password"],
            "domain": {"name": auth["user_domain_name"]}}}}
    return json.dumps({"auth": {"identity": identity}}).encode()


def request(url, trust, want, data=None, headers=None):
    """One request on a connection of its own. Another status raises OSError."""
    call = urllib.request.Request(url, data=data, headers={
        "Content-Type": "application/json", "Accept": "application/json", **(headers or {})})
    opener = urllib.request.build_opener(
        urllib.request.ProxyHandler({}), urllib.request.HTTPSHandler(context=trust))
    with opener.open(call, timeout=TIMEOUT) as response:
        body = response.read()
        if response.status != want:
            raise OSError("HTTP %d, want %d" % (response.status, want))
        return response.headers, json.loads(body)


def sign_in(base, auth, trust, headers=None):
    """A token and the catalog Keystone sent with it."""
    answer, body = request(base + "/auth/tokens", trust, 201, sign_in_body(auth), headers)
    return answer["X-Subject-Token"], body["token"].get("catalog", [])


def check_token(base, token, trust, headers=None):
    request(base + "/auth/tokens", trust, 200, headers={
        "X-Auth-Token": token, "X-Subject-Token": token, **(headers or {})})


class Counters:
    def __init__(self):
        self.requests = self.failures = 0
        self.printed = time.monotonic()

    def attempt(self, name, call, *arguments):
        """The result of the call, or None after a failed request."""
        self.requests += 1
        try:
            return call(*arguments)
        except (OSError, ValueError, KeyError, http.client.HTTPException) as error:
            self.failures += 1
            print("FAIL %d %s: %s: %s" % (time.time(), name, type(error).__name__, error))
            return None

    def report(self):
        if time.monotonic() - self.printed >= REPORT_SECONDS:
            self.printed = time.monotonic()
            print("requests %d failures %d" % (self.requests, self.failures))


def internal(catalog, service):
    for entry in catalog:
        for endpoint in entry["endpoints"]:
            if entry["type"] == service and endpoint["interface"] == "internal":
                return endpoint["url"].rstrip("/")
    raise KeyError("no internal endpoint of type %s in the catalog" % service)


def run_catalog(counters):
    held, since, addresses = None, 0.0, ""

    def document_sign_in():
        auth, trust = read_document()
        return sign_in(auth["auth_url"].rstrip("/"), auth, trust) + (trust,)

    while True:
        fresh = counters.attempt("sign in", document_sign_in)
        if fresh:
            now = "CATALOG " + " ".join(sorted(
                "%s=%s" % (entry["type"], endpoint["url"])
                for entry in fresh[1] for endpoint in entry["endpoints"]))
            if now != addresses:
                addresses = now
                print(now)
            if held is None or time.monotonic() - since >= SESSION_SECONDS:
                held, since = fresh, time.monotonic()
        if held:
            token, catalog, trust = held
            counters.attempt("list resource providers", lambda: request(
                internal(catalog, "placement") + "/resource_providers", trust, 200,
                headers={"X-Auth-Token": token}))
            counters.attempt("check the token", lambda: check_token(
                internal(catalog, "identity"), token, trust))
        counters.report()
        time.sleep(1)


def run_gateway(counters, address, host):
    base, headers = "http://%s/v3" % address, {"Host": host}
    for _ in range(60):
        try:
            sign_in(base, *read_document(), headers)
            break
        except OSError as error:
            print("waiting for the route: %s" % error)
            time.sleep(1)
    while True:
        auth, trust = read_document()
        fresh = counters.attempt("sign in", sign_in, base, auth, trust, headers)
        if fresh:
            counters.attempt("check the token", check_token, base, fresh[0], trust, headers)
        counters.report()
        time.sleep(1)


def run_latency(address):
    auth, trust = read_document()
    taken = {}

    def measure(name, scheme, call, *arguments):
        began = time.perf_counter()
        result = call(*arguments)
        taken.setdefault((name, scheme), []).append((time.perf_counter() - began) * 1000)
        return result

    for _ in range(100):
        for scheme in ("http", "https"):
            base = "%s://%s/v3" % (scheme, address)
            token, _catalog = measure("sign-in", scheme, sign_in, base, auth, trust)
            measure("token-check", scheme, check_token, base, token, trust)
    for (name, scheme), values in sorted(taken.items()):
        print("LATENCY %s %s p50 %.1f ms (n=%d)" % (name, scheme, statistics.median(values), len(values)))


if __name__ == "__main__":
    mode, arguments = sys.argv[1], sys.argv[2:]
    if mode == "catalog":
        run_catalog(Counters())
    elif mode == "gateway":
        run_gateway(Counters(), *arguments)
    elif mode == "latency":
        run_latency(*arguments)
    else:
        sys.exit("usage: api_client.py catalog | gateway <address> <host name> | latency <host>:<port>")
