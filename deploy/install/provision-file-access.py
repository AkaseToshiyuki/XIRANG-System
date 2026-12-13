#!/usr/bin/python3 -I
"""Install a restricted controller file key on an enrolled Linux storage source."""
import argparse
import base64
import fcntl
import hashlib
import json
import os
from pathlib import Path
import pwd
import re
import stat
import subprocess
import sys
import tempfile


AGENT = "/usr/local/bin/xirang-agent"
ACTIONS = ("stats", "file-list", "file-read", "file-write", "file-mkdir", "file-rename", "file-delete")


def restricted_key(public, fingerprint):
    fields = public.strip().split()
    if len(public.strip().splitlines()) != 1 or len(fields) < 2 or fields[0] != "ssh-ed25519":
        raise ValueError("expected one controller Ed25519 public key")
    key = base64.b64decode(fields[1], validate=True)
    header = b"\0\0\0\x0bssh-ed25519\0\0\0\x20"
    if key[:len(header)] != header or len(key) != len(header) + 32:
        raise ValueError("invalid Ed25519 public key")
    actual = "SHA256:" + base64.b64encode(hashlib.sha256(key).digest()).decode().rstrip("=")
    if actual != fingerprint:
        raise ValueError("controller public key fingerprint differs")
    blob = base64.b64encode(key).decode()
    return f'restrict,command="{AGENT} file-ssh" ssh-ed25519 {blob}', blob


def append_restricted_key(home, line, blob):
    # Runs as the login user. Root never opens a writable account-controlled path.
    os.chdir(home)
    Path(".ssh").mkdir(mode=0o700, exist_ok=True)
    directory = os.open(".ssh", os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        if os.fstat(directory).st_mode & 0o022:
            raise ValueError("SSH directory is writable by another account")
        fd = os.open("authorized_keys", os.O_RDWR | os.O_APPEND | os.O_CREAT | os.O_NOFOLLOW | os.O_NONBLOCK,
                     0o600, dir_fd=directory)
        with os.fdopen(fd, "r+b", buffering=0) as stream:
            st = os.fstat(fd)
            if not stat.S_ISREG(st.st_mode) or st.st_nlink != 1 or st.st_mode & 0o022:
                raise ValueError("unsafe authorized_keys")
            fcntl.flock(fd, fcntl.LOCK_EX)
            data = stream.read()
            matched = False
            for key_line in data.splitlines():
                if key_line.lstrip().startswith(b"#") or blob.encode() not in key_line.split():
                    continue
                if key_line.strip() != line.encode():
                    raise ValueError("controller key already has a different authorization; review it before migration")
                matched = True
            if not matched:
                entry = (b"\n" if data and not data.endswith(b"\n") else b"") + line.encode() + b"\n"
                if stream.write(entry) != len(entry):
                    raise OSError("incomplete restricted key write")
            os.fsync(fd)
            os.fsync(directory)
    finally:
        os.close(directory)


def install_user_key(account, line, blob):
    pid = os.fork()
    if pid == 0:
        try:
            os.setgroups([])
            os.setgid(account.pw_gid)
            os.setuid(account.pw_uid)
            append_restricted_key(account.pw_dir, line, blob)
        except Exception as exc:
            os.write(2, f"{exc}\n".encode())
            os._exit(1)
        os._exit(0)
    if os.waitpid(pid, 0)[1]:
        raise RuntimeError("could not install restricted file key")


def sudo_policy(user):
    if not re.fullmatch(r"[a-z_][a-z0-9_-]{0,31}", user):
        raise ValueError("invalid local SSH user")
    return "".join(f"{user} ALL=(root) NOPASSWD: {AGENT} mount-helper {action} *\n" for action in ACTIONS)


def install(account, line, blob):
    rules = sudo_policy(account.pw_name)
    directory = Path("/etc/sudoers.d")
    target = directory / ("xirang-files-" + account.pw_name)
    # Serialize concurrent attempts, including rollback after a key-write failure.
    lock = os.open(directory, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(lock, fcntl.LOCK_EX)
        created = False
        with tempfile.NamedTemporaryFile("w", dir=directory, prefix=".xirang-files-") as staging:
            staging.write(rules)
            staging.flush()
            os.fchmod(staging.fileno(), 0o440)
            os.fsync(staging.fileno())
            subprocess.run(["/usr/sbin/visudo", "-cf", staging.name], check=True)
            try:
                os.link(staging.name, target)
                created = True
            except FileExistsError:
                st = target.lstat()
                if (not stat.S_ISREG(st.st_mode) or st.st_uid != 0 or stat.S_IMODE(st.st_mode) != 0o440
                        or target.read_text() != rules):
                    raise ValueError("existing managed sudo policy differs")
        try:
            subprocess.run(["/usr/sbin/visudo", "-c"], check=True)
            os.fsync(lock)
            install_user_key(account, line, blob)
        except BaseException:
            if created:
                target.unlink()
                os.fsync(lock)
            raise
    finally:
        os.close(lock)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--node-id", required=True, help="enrolled source node ID from the controller")
    parser.add_argument("--ssh-user", required=True, help="management SSH user configured for that node")
    parser.add_argument("--fingerprint", required=True, help="SHA256 fingerprint read from the trusted controller")
    args = parser.parse_args()
    if os.geteuid() != 0:
        raise ValueError("run on the storage source as root")
    state = json.loads(Path("/var/lib/xirang-agent/state.json").read_bytes())
    if state.get("nodeId") != args.node_id or not args.node_id:
        raise ValueError("source node ID differs from the local enrollment")
    account = pwd.getpwnam(args.ssh_user)
    if account.pw_uid == 0:
        raise ValueError("select a non-root management SSH user")
    subprocess.run([AGENT, "file-ssh", "--check"], check=True)
    public = sys.stdin.buffer.read(8193)
    if len(public) > 8192:
        raise ValueError("public key input is too long")
    line, blob = restricted_key(public.decode(), args.fingerprint)
    install(account, line, blob)
    print("Restricted file key installed for", account.pw_name, "on", args.node_id)


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, KeyError, RuntimeError, subprocess.CalledProcessError) as exc:
        sys.exit(str(exc))
