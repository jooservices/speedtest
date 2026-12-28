#!/usr/bin/env python3
"""Computes the opaque probe_id on the trusted host (JOOST-245).

    sh probe.sh -config | python3 -I probe_id.py --key-file PATH --repo-root DIR

stdin is the canonical configuration message of `probe.sh -config` (it contains the base path, so it is read from a pipe, never from argv).
stdout is exactly 12 lower-case hex digits: the first 48 bits of HMAC-SHA256(key, message). The key is 32 random bytes written as 64 hex
digits to a file that must live OUTSIDE the repository (an ignored file inside the tree can still reach build, scan and archive contexts),
be a regular file owned by the caller with mode 0600, in a directory that only the caller can write to. It is created on first use with an
fsynced temporary file published with a no-replace link, so racing callers never overwrite each other and no partial key is visible. Nothing secret is ever printed; every failure is a short message on stderr,
exit status 1, and no digits on stdout (the caller must then not start a probe).
"""
import argparse
import hashlib
import hmac
import os
import re
import secrets
import stat
import sys

KEY_RE = re.compile(rb"[0-9a-f]{64}\n?")
MAX_MESSAGE = 8192


class Refused(Exception):
    pass


def inside(path, root):
    path, root = os.path.realpath(path), os.path.realpath(root)
    return path == root or path.startswith(root.rstrip(os.sep) + os.sep)


def check_location(key_file, repo_root):
    if not os.path.isabs(key_file):
        raise Refused("the probe key path must be absolute")
    if inside(os.path.dirname(key_file) or "/", repo_root):
        raise Refused("the probe key must live outside the repository")
    directory = os.path.dirname(key_file)
    os.makedirs(directory, mode=0o700, exist_ok=True)
    st = os.stat(directory)
    if st.st_uid != os.geteuid() or st.st_mode & 0o022:
        raise Refused("the probe key directory must be owned by the caller and not group or world writable")


def create_key(key_file):
    # The key is written and fsynced as a private temporary file in the same trusted directory, then published with link(): link never
    # replaces, so a reader of key_file sees either no file or a complete key, a crash or a full disk leaves no partial key, and the loser of a
    # race (FileExistsError) validates the winner's key instead of overwriting it. An existing malformed key is never replaced.
    directory = os.path.dirname(key_file)
    tmp = os.path.join(directory, f".probe-id.{secrets.token_hex(8)}.tmp")
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    try:
        os.fchmod(fd, 0o600)  # a restrictive caller umask (e.g. 0277) must not leave the key at 0400, which read_key refuses
        with os.fdopen(fd, "w") as f:
            f.write(secrets.token_hex(32) + "\n")
            f.flush()
            os.fsync(f.fileno())
        try:
            os.link(tmp, key_file)
        except FileExistsError:
            return False
        dfd = os.open(directory, os.O_RDONLY)
        try:
            os.fsync(dfd)
        finally:
            os.close(dfd)
        return True
    finally:
        try:
            os.unlink(tmp)
        except OSError:
            pass


def read_key(key_file):
    # O_NONBLOCK: opening a FIFO at the key path for reading must not wait for a writer; the type is checked on the opened descriptor before any read.
    try:
        fd = os.open(key_file, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    except OSError:
        raise Refused("the probe key cannot be opened (it must be a regular file, not a link)")
    with os.fdopen(fd, "rb") as f:
        st = os.fstat(f.fileno())
        if not stat.S_ISREG(st.st_mode) or st.st_uid != os.geteuid() or stat.S_IMODE(st.st_mode) != 0o600:
            raise Refused("the probe key must be a regular file owned by the caller with mode 0600")
        data = f.read(128)
    if not KEY_RE.fullmatch(data):
        raise Refused("the probe key does not hold exactly 64 lower-case hex digits")
    return bytes.fromhex(data.decode().strip())


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--key-file", required=True)
    ap.add_argument("--repo-root", required=True)
    args = ap.parse_args()
    try:
        message = sys.stdin.buffer.read(MAX_MESSAGE + 1)
        if not message or len(message) > MAX_MESSAGE:
            raise Refused("the probe configuration message is empty or too large")
        check_location(args.key_file, args.repo_root)
        if create_key(args.key_file):
            print("created a probe key (mode 0600, outside the repository); keep it: replacing it gives every probe a new identity", file=sys.stderr)
        key = read_key(args.key_file)
        print(hmac.new(key, message, hashlib.sha256).hexdigest()[:12])
    except (Refused, OSError) as e:
        print(f"probe_id: {e if isinstance(e, Refused) else 'the probe key cannot be created or read'}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
