# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Prove the CA certificates of a file in both CA stores of an image.

docs/guides/add-a-private-ca-to-a-service-image.md runs it in the image with
the certificate file on stdin, and so does the build job of
.github/workflows/custom-image.yaml:

    docker run --rm -i keystone:2026.1 python -c "$(cat stores.py)" \\
        <nix/extra-ca-certificates.crt

It compares the certificates by content with the system bundle, which the
default context of ssl reads, and with the cacert.pem of certifi, which
requests reads, so it needs no network and works for any CA. It prints one
line per store, such as "system 1 of 1". A certificate that is no CA
certificate is not listed in a store and counts as missing.

Exit codes: 0 when both stores hold every certificate, 1 when a store lacks
one, and 1 with "no certificate on stdin" when stdin holds none.
"""

# region stores
import re, ssl, sys
import certifi

pem = re.findall("-----BEGIN CERTIFICATE-----.+?-----END CERTIFICATE-----", sys.stdin.read(), re.S)
want = {ssl.PEM_cert_to_DER_cert(p) for p in pem}
if not want:
    sys.exit("no certificate on stdin")
missing = 0
for name, cafile in (("system", None), ("certifi", certifi.where())):
    have = set(ssl.create_default_context(cafile=cafile).get_ca_certs(binary_form=True))
    print(name, len(want & have), "of", len(want))
    missing += len(want - have)
sys.exit(1 if missing else 0)
# endregion stores
