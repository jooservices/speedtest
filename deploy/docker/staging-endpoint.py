#!/usr/bin/env python3
"""Validate a staging bind address and port; print the client host and the listen address.

Usage: staging-endpoint.py BIND PORT
Shared by entrypoint.sh and stg-deploy.sh. BIND must be a literal IPv4 or IPv6 address (no zone, brackets,
port, path or userinfo); PORT must be 1..65535 without leading zeros. On success one line "HOST LISTEN" is
printed: HOST is what a local client connects to (wildcards map to loopback, IPv6 is bracketed) and LISTEN
is BIND:PORT for the server. On error the message goes to stderr and the exit status is non-zero.
"""
import ipaddress
import sys


def endpoint(bind, port):
    if not (port.isascii() and port.isdigit() and len(port) <= 5 and not port.startswith("0") and int(port) <= 65535):
        raise ValueError("STAGING_PORT must be 1..65535")
    try:
        if not bind.isascii() or "%" in bind:
            raise ValueError(bind)
        ip = ipaddress.ip_address(bind)
    except ValueError:
        raise ValueError("STAGING_BIND must be a literal IPv4 or IPv6 address") from None
    client = ipaddress.ip_address("::1" if ip.version == 6 else "127.0.0.1") if ip.is_unspecified else ip
    fmt = "[{}]" if ip.version == 6 else "{}"
    return fmt.format(client), fmt.format(ip) + ":" + port


def main(argv):
    if len(argv) != 3:
        print("usage: staging-endpoint.py BIND PORT", file=sys.stderr)
        return 2
    try:
        host, listen = endpoint(argv[1], argv[2])
    except ValueError as err:
        print(err, file=sys.stderr)
        return 1
    print(host, listen)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
