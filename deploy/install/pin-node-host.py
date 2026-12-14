#!/usr/bin/python3 -I
"""Pin a worker's independently verified SSH host public key on the controller."""
import argparse
import fcntl
import ipaddress
import os
from pathlib import Path
import stat
import subprocess
import sys


def pin(address, fingerprint, public, path):
    if str(ipaddress.ip_address(address)) != address or "%" in address:
        raise ValueError("use the canonical management IP without a zone or port")
    fields = public.split()
    if len(public.strip().splitlines()) != 1 or len(fields) < 2 or fields[0] != "ssh-ed25519":
        raise ValueError("expected a single Ed25519 SSH host public key")
    key = " ".join(fields[:2])
    result = subprocess.run(["ssh-keygen", "-lf", "-", "-E", "sha256"], input=key + "\n",
                            capture_output=True, text=True, check=True)
    if result.stdout.split()[1] != fingerprint:
        raise ValueError("host public key differs from the trusted fingerprint")

    # Serialize with the controller installer. Never replace a changed key,
    # even if the existing known_hosts entry uses a hashed address.
    directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(directory, fcntl.LOCK_EX)
        flags = os.O_RDWR | os.O_APPEND | os.O_NONBLOCK | os.O_NOFOLLOW
        with os.fdopen(os.open(path.name, flags, dir_fd=directory), "r+b") as stream:
            info = os.fstat(stream.fileno())
            if (not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or
                    info.st_uid != os.geteuid() or info.st_mode & 0o022):
                raise ValueError("expected a protected known_hosts owned by the controller user")
            found = subprocess.run(["ssh-keygen", "-F", address, "-f", str(path)],
                                   capture_output=True, text=True)
            if found.returncode == 0:
                rows = [line.split() for line in found.stdout.splitlines() if not line.startswith("#")]
                if not rows or any(row[1:3] != fields[:2] for row in rows):
                    raise ValueError("existing host key differs; verify the node before any key rotation")
                return False
            if found.returncode != 1 or found.stderr or found.stdout:
                raise ValueError("cannot check existing host keys")
            prefix = b""
            if info.st_size:
                stream.seek(-1, os.SEEK_END)
                if stream.read(1) != b"\n":
                    prefix = b"\n"
            stream.write(prefix + f"{address} {key}\n".encode())
            stream.flush()
            os.fsync(stream.fileno())
            return True
    finally:
        os.close(directory)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--address", required=True)
    parser.add_argument("--fingerprint", required=True)
    parser.add_argument("--known-hosts", type=Path, default=Path("/var/lib/xirang/ssh/known_hosts"))
    args = parser.parse_args()
    try:
        public = sys.stdin.read(8193)
        if len(public) > 8192:
            raise ValueError("host public key input is too long")
        added = pin(args.address, args.fingerprint, public, args.known_hosts)
        print("SSH host key added." if added else "SSH host key already verified.")
    except (OSError, ValueError, subprocess.CalledProcessError) as exc:
        sys.exit(str(exc))
