# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Ask the VNC display of a guest who may open its console.

    vnc_tls_probe.py <address> <port> <directory>

The address is the one the certificate of the display has to name. The directory
holds the CA of the displays (ca.crt), the client certificate of the console proxy
(tls.crt and tls.key), and a client certificate another CA signed (other.crt and
other.key).

Each case opens a connection of its own and prints one line, "OK <case>: <answer>"
or "FAIL <case>: <answer>":

    offer           the display offers the security type VeNCrypt and no other
    none            it closes the connection of a client that asks for None
    no-certificate  it closes the connection of a client without a certificate
    other-ca        it closes the connection of a client of another CA
    proxy           it opens the console for the certificate of the console proxy,
                    and its own certificate is valid for the address. The line ends
                    in "serial=<hex>", the serial number of that certificate.

A console is open once the display has sent ServerInit, the message with the size
and the name of its screen. A finished TLS handshake does not count: TLS 1.3 lets a
client finish it before the display has judged the client's certificate.

The exit status is 0 when every case is OK. VNC_TLS_PROBE_TIMEOUT sets how many
seconds one read may take.
"""

import os
import socket
import ssl
import struct
import sys
from collections.abc import Callable

TIMEOUT = float(os.environ.get("VNC_TLS_PROBE_TIMEOUT", "15"))

# The numbers of RFC 6143, and of VeNCrypt for the two after them.
RFB_VERSION = b"RFB 003.008\n"
SECURITY_NONE = 1
SECURITY_VENCRYPT = 19
VENCRYPT_VERSION = b"\x00\x02"
VENCRYPT_X509_NONE = 260


class Refused(Exception):
    """The display ended the connection before it sent ServerInit."""


class Unexpected(Exception):
    """The display gave an answer the case has no place for."""


def read(connection: socket.socket, length: int) -> bytes:
    """The next bytes of the display. Refused when it ends the connection first."""
    data = b""
    while len(data) < length:
        try:
            chunk = connection.recv(length - len(data))
        except (ssl.SSLError, ConnectionResetError) as error:
            raise Refused(str(error)) from error
        if not chunk:
            raise Refused("the display closed the connection")
        data += chunk
    return data


def read_number(connection: socket.socket) -> int:
    return struct.unpack("!I", read(connection, 4))[0]


def security_types(connection: socket.socket) -> list[int]:
    """Exchange the protocol versions and read the security types on offer."""
    version = read(connection, 12)
    if version != RFB_VERSION:
        raise Unexpected("the display greets with %r" % version)
    connection.sendall(RFB_VERSION)
    return list(read(connection, read(connection, 1)[0]))


def open_console(connection: socket.socket) -> str:
    """Read the SecurityResult and ServerInit, and return the name of the screen."""
    result = read_number(connection)
    if result != 0:
        reason = read(connection, read_number(connection)).decode(errors="replace").rstrip("\0")
        # A refusal counts once the display has ended the connection as well.
        try:
            read(connection, 1)
        except Refused as error:
            raise Refused("SecurityResult %d, %s" % (result, reason)) from error
        raise Unexpected("the display goes on after SecurityResult %d" % result)
    connection.sendall(b"\x01")  # ClientInit: share the screen.
    width, height = struct.unpack("!HH16x", read(connection, 20))
    name = read(connection, read_number(connection)).decode(errors="replace")
    return "%dx%d %s" % (width, height, name)


def start_tls(connection: socket.socket, address: str, context: ssl.SSLContext) -> ssl.SSLSocket:
    """Choose VeNCrypt with certificates and no password, and start TLS."""
    connection.sendall(bytes([SECURITY_VENCRYPT]))
    version = read(connection, 2)
    connection.sendall(VENCRYPT_VERSION)
    if version != VENCRYPT_VERSION or read(connection, 1) != b"\x00":
        raise Unexpected("the display speaks VeNCrypt %d.%d" % tuple(version))
    subtypes = [read_number(connection) for _ in range(read(connection, 1)[0])]
    if subtypes != [VENCRYPT_X509_NONE]:
        raise Unexpected("the display offers the VeNCrypt types %s" % subtypes)
    connection.sendall(struct.pack("!I", VENCRYPT_X509_NONE))
    if read(connection, 1) != b"\x01":
        raise Unexpected("the display turned down the VeNCrypt type it offers")
    try:
        return context.wrap_socket(connection, server_hostname=address)
    except ssl.SSLCertVerificationError as error:
        raise Unexpected("the certificate of the display: %s" % error.verify_message) from error
    except (ssl.SSLError, ConnectionResetError) as error:
        raise Refused(str(error)) from error


class Probe:
    def __init__(self, address: str, port: int, directory: str) -> None:
        self.address = address
        self.port = port
        self.directory = directory

    def path(self, name: str) -> str:
        return os.path.join(self.directory, name)

    def connect(self) -> socket.socket:
        return socket.create_connection((self.address, self.port), TIMEOUT)

    def console(self, pair: str | None) -> tuple[str, str]:
        """The screen and the serial number the display shows a client with this pair."""
        context = ssl.create_default_context(cafile=self.path("ca.crt"))
        if pair:
            context.load_cert_chain(self.path(pair + ".crt"), self.path(pair + ".key"))
        with self.connect() as connection:
            security_types(connection)
            with start_tls(connection, self.address, context) as encrypted:
                certificate = encrypted.getpeercert() or {}
                return open_console(encrypted), str(certificate.get("serialNumber"))

    def offer(self) -> str:
        with self.connect() as connection:
            offered = security_types(connection)
        if offered != [SECURITY_VENCRYPT]:
            raise Unexpected("the display offers the security types %s" % offered)
        return "the display offers the security type %d and no other" % SECURITY_VENCRYPT

    def none(self) -> str:
        def ask() -> str:
            with self.connect() as connection:
                security_types(connection)
                connection.sendall(bytes([SECURITY_NONE]))
                return open_console(connection)

        return refusal(ask)

    def no_certificate(self) -> str:
        return refusal(lambda: self.console(None)[0])

    def other_ca(self) -> str:
        return refusal(lambda: self.console("other")[0])

    def proxy(self) -> str:
        screen, serial = self.console("tls")
        return "the console %s is open at %s serial=%s" % (screen, self.address, serial)


def refusal(ask: Callable[[], str]) -> str:
    """Why the display refused the client. Unexpected when the console opened."""
    try:
        screen = ask()
    except Refused as error:
        return "refused: %s" % error
    raise Unexpected("the console %s is open" % screen)


def main(arguments: list[str]) -> int:
    if len(arguments) != 3:
        print("usage: vnc_tls_probe.py <address> <port> <directory>", file=sys.stderr)
        return 2
    probe = Probe(arguments[0], int(arguments[1]), arguments[2])
    failed = 0
    for name, case in (("offer", probe.offer), ("none", probe.none),
                       ("no-certificate", probe.no_certificate),
                       ("other-ca", probe.other_ca), ("proxy", probe.proxy)):
        try:
            print("OK %s: %s" % (name, case()))
        except (Refused, Unexpected, OSError) as error:
            failed += 1
            print("FAIL %s: %s: %s" % (name, type(error).__name__, error))
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
