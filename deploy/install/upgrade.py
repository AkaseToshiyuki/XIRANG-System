"""Local, root-only native release switch. No remotely supplied command or destination."""
import base64
import contextlib
import datetime
import fcntl
import grp
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import ssl
import subprocess
import sys
import tarfile
import tempfile
import time
import urllib.request

STATE = Path("/var/lib/xirang-agent")
ADMIN = Path("/var/lib/xirang/admin.token")
STAGE = Path("/run/xirang-native")
WEB = Path("/usr/local/share/xirang/web")
BACKUPS = Path("/var/backups")
UNITS = Path("/etc/systemd/system")
TOOLS = ("xirangd", "xirang-agent", "xirangctl", "xirang-maint", "xirang-interactive", "xirang-mpi-adapter")
MAX_ARCHIVE = 256 << 20

# Signed release lineage. A matching version alone can never authorize a
# replacement. Both receiver and controller enforce the exact predecessor.
SUPERSEDED = {}


def can_replace(old_version, old_commit, version, commit):
    return (numeric(old_version) < numeric(version) or
            (old_version == version and old_commit != commit and commit not in SUPERSEDED.get(version, set())
             and old_commit in SUPERSEDED.get(version, set())))


def matches_agent(row, info):
    if row["agentVersion"] != info["version"]:
        return False
    return (numeric(info["version"]) < (1, 7, 0) or
            "native-build-v1/" + info["commit"] in (row.get("capabilities") or []))



def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def numeric(version):
    require(re.fullmatch(r"(?:0|[1-9]\d{0,8})(?:\.(?:0|[1-9]\d{0,8})){2}", version, re.ASCII),
            "Expected a stable release version")
    return tuple(map(int, version.split(".")))


def run(*args, timeout=40):
    return subprocess.check_output(list(map(str, args)), timeout=timeout, text=True).strip()


def executable(unit):
    pid = int(run("systemctl", "show", "-p", "MainPID", "--value", unit))
    require(pid > 1, unit + " is not running")
    path = Path(os.readlink("/proc/%d/exe" % pid))
    require(path.name == unit and path.parent in (Path("/usr/local/bin"), Path("/usr/local/lib/xirang/bin"))
            and path.resolve() == path and path.stat().st_uid == 0, "Unsupported service executable")
    return path


def agent_version(path):
    result = run(path, "version").split()
    require(result[:2] == ["XIRANG", "agent"], "Unexpected agent")
    numeric(result[2])
    return result[2]


def digest(path):
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def verified_copy(source, target, sums):
    entries = [line.split()[0] for line in sums.decode("ascii").splitlines()
               if len(line.split()) == 2 and line.split()[1] == source.name]
    require(source.is_file() and not source.is_symlink() and 0 < source.stat().st_size <= MAX_ARCHIVE,
            "Missing or invalid release archive " + source.name)
    shutil.copyfile(source, target)
    require(entries == [digest(target)], "Native release digest mismatch or ambiguous manifest")
    target.chmod(0o640)


def unpack(archive, dest):
    prefix = archive.name[:-7] + "/"
    required = {"bin/" + name for name in TOOLS} | {"share/xirang/web/index.html"}
    seen = set()
    total = 0
    with tarfile.open(archive, "r:gz") as tar:
        for entry in tar:
            if not entry.name.startswith(prefix):
                continue
            name = entry.name[len(prefix):]
            if name not in required and not re.fullmatch(
                    r"(?:deploy/install/mpi\.sh|share/xirang/web/(?:assets|brand)/[a-zA-Z0-9_.-]+|deploy/systemd/xirang-native-update\.(?:service|timer))", name):
                continue
            total += entry.size
            require(name not in seen and entry.isfile() and 0 < entry.size <= 128 << 20 and total <= 512 << 20,
                    "Invalid release member " + name)
            seen.add(name)
            path = dest / name
            path.parent.mkdir(mode=0o755, parents=True, exist_ok=True)
            with tar.extractfile(entry) as reader, path.open("xb") as writer:
                shutil.copyfileobj(reader, writer)
            path.chmod(0o755 if name.startswith("bin/") else 0o644)
    require(required <= seen, "Incomplete native release")


def wait(check, label, seconds=120):
    deadline = time.monotonic() + seconds
    while True:
        try:
            if check():
                return
        except (OSError, subprocess.CalledProcessError, ValueError):
            pass
        if time.monotonic() >= deadline:
            raise RuntimeError("Timed out waiting for " + label)
        time.sleep(2)


def replace(source, target):
    require(target.resolve() == target and not target.is_symlink(), "Unexpected installation path " + str(target))
    if not target.parent.exists():
        target.parent.mkdir(mode=0o755)
        target.parent.chmod(0o755)
    with tempfile.NamedTemporaryFile(dir=target.parent, delete=False) as tmp:
        try:
            with source.open("rb") as f:
                shutil.copyfileobj(f, tmp)
            tmp.flush()
            os.fchmod(tmp.fileno(), source.stat().st_mode & 0o755)
            os.fsync(tmp.fileno())
            os.replace(tmp.name, target)
        finally:
            if os.path.exists(tmp.name):
                os.unlink(tmp.name)


def interactive():
    units = run("systemctl", "list-units", "--no-legend", "--plain", "--state=active",
                "xirang-interactive-ia_*.service")
    result = {}
    for line in units.splitlines():
        name = line.split()[0]
        values = run("systemctl", "show", name, "--property=InvocationID,MainPID,ActiveState,"
                     "BindsTo,PartOf,Requires,Requisite,Conflicts,StopPropagatedFrom")
        props = dict(line.split("=", 1) for line in values.splitlines())
        require("xirang-agent.service" not in values and "xirangd.service" not in values
                and props.get("ActiveState") == "active" and int(props.get("MainPID", "0")) > 1
                and re.fullmatch(r"[0-9a-f]{32}", props.get("InvocationID", ""))
                and props["InvocationID"] != "0" * 32,
                "Interactive supervisor is not independent")
        # systemd enumerates dependencies in arbitrary order after daemon-reload.
        # Preserve the complete relationship sets as well as PID and invocation.
        result[name] = {key: sorted(value.split()) for key, value in props.items()}
    return result


def prepare_mpi(tree):
    script = tree / "deploy/install/mpi.sh"
    if script.is_file():
        subprocess.run(["/bin/sh", str(script)], timeout=240, check=True)


def switch(tree, controller, ready, install_timer=True):
    agent = executable("xirang-agent")
    if controller:
        require(executable("xirangd").parent == agent.parent, "Controller and agent paths differ")
    before = interactive()
    BACKUPS.mkdir(exist_ok=True)
    backup = Path(tempfile.mkdtemp(prefix="xirang-switch-", dir=str(BACKUPS)))
    files = [(tree / "bin" / name, agent.parent / name) for name in TOOLS]
    if agent.parent == Path("/usr/local/lib/xirang/bin"):
        # Atomic replacement breaks the hard link used by older installations.
        alias = Path("/usr/local/bin/xirang-interactive")
        if alias.exists():
            require(not alias.is_symlink() and alias.stat().st_uid == 0
                    and digest(alias) == digest(agent.parent / alias.name),
                    "Check the legacy interactive executable before upgrading")
            files.append((tree / "bin" / alias.name, alias))
    if controller:
        web = tree / "share/xirang/web"
        files += [(p, WEB / p.relative_to(web)) for p in sorted(web.rglob("*"), key=lambda p: p.name == "index.html") if p.is_file()]
    elif install_timer:
        for suffix in ("service", "timer"):
            name = "xirang-native-update." + suffix
            src = tree / "deploy/systemd" / name
            if suffix == "service":
                src.write_text(src.read_text().replace("/usr/local/bin/xirang-agent", str(agent)))
            files.append((src, UNITS / name))
    saved, restarted, aliases = [], [], []
    try:
        for src, dst in files:
            require(src.is_file() and not dst.is_symlink(), "Invalid switch target " + str(dst))
            if dst.is_file() and digest(src) == digest(dst):
                continue
            old = backup / dst.relative_to("/")
            if dst.exists():
                old.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(dst, old)
            replace(src, dst)
            saved.append((old, dst))
        for vendor in ("openmpi", "mpich"):
            link = agent.parent / ("xirang-mpi-adapter-" + vendor)
            if not link.exists() and not link.is_symlink():
                link.symlink_to("xirang-mpi-adapter")
                aliases.append(link)
        if not controller and install_timer:
            if any(dst.parent == UNITS for _, dst in saved):
                run("systemctl", "daemon-reload")
            run("systemctl", "enable", "--now", "xirang-native-update.timer")
        for unit in (["xirangd", "xirang-agent"] if controller else ["xirang-agent"]):
            restarted.append(unit)
            run("systemctl", "restart", unit, timeout=180)
            if unit == "xirangd":
                wait(ready, "authenticated controller readiness", 300)
            wait(lambda: running_binary(unit, tree / "bin" / unit), unit)
        after = interactive()
        require(before == after, "Interactive supervisor changed")
    except BaseException:
        for link in aliases:
            link.unlink(missing_ok=True)
        for old, dst in reversed(saved):
            if old.exists():
                replace(old, dst)
            elif dst.parent == UNITS:
                dst.unlink()
        if not controller and install_timer and any(dst.parent == UNITS for _, dst in saved):
            run("systemctl", "daemon-reload")
        for unit in restarted:
            run("systemctl", "restart", unit, timeout=180)
        raise
    return str(backup)


def running_binary(unit, source):
    pid = int(run("systemctl", "show", "-p", "MainPID", "--value", unit))
    return pid > 1 and digest(Path("/proc/%d/exe" % pid)) == digest(source)


def check_work(api, node):
    if numeric(api("version")["version"]) >= (1, 6, 4):
        require(api("system/native-readiness?nodeId=" + node)["ready"] is True,
                "Active assignment or build, retry after it finishes")
        return
    # A truncated historical list must never be interpreted as an idle node.
    for kind in ("jobs", "builds"):
        entries = api(kind + "?limit=1000&view=summary")["items"] or []
        require(len(entries) < 1000, "Incomplete work enumeration")
        for job in entries:
            if job["status"] in ("succeeded", "failed", "canceled", "pending", "queued"):
                continue
            if kind == "jobs" and job.get("kind") == "interactive" and job["status"] == "running":
                continue
            if kind == "jobs" and job.get("nodeId") and not job.get("allocation") and job["nodeId"] != node:
                continue
            raise RuntimeError("Active assignment or build, retry after it finishes")


def online_api():
    state = json.loads((STATE / "state.json").read_text())
    base = state["serverUrl"]
    require(re.fullmatch(r"https://[A-Za-z0-9.:\[\]-]+", base) and re.fullmatch("[a-f0-9]+", state["identity"]),
            "Expected local enrolled HTTPS identity")
    ca = STATE / "identities" / state["identity"] / "ca.crt"
    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, *args):
            return None
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect(),
                                        urllib.request.HTTPSHandler(context=ssl.create_default_context(cafile=str(ca))))
    token = ADMIN.read_text().strip()

    def api(endpoint, body=None):
        request = urllib.request.Request(base + "/api/v1/" + endpoint,
                                         data=json.dumps(body).encode() if body is not None else None,
                                         headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"})
        with opener.open(request, timeout=900 if endpoint.startswith("system/backups") else 15) as response:
            return json.load(response)
    return state["nodeId"], api


def backup_controller(api, verifier):
    # A pre-1.6.4 controller can finish a snapshot after its HTTP write
    # deadline. Never repeat the POST or accept an older snapshot.
    def inventory():
        return {item["id"]: item for item in api("system/backups?view=inventory")["items"] or []}

    previous = inventory()
    started = time.time()
    try:
        item = api("system/backups", {})
    except (TimeoutError, ConnectionError, ssl.SSLError, http.client.IncompleteRead):
        current = inventory()
        fresh = current.keys() - previous.keys()
        require(len(fresh) == 1, "Missing or ambiguous backup after lost response")
        item = current[fresh.pop()]
    name = item["id"]
    require(name not in previous and re.fullmatch(r"backup-[0-9]{8}T[0-9]{6}Z-[0-9a-f]{12}", name)
            and started - 1 <= timestamp(item["createdAt"]).timestamp() <= time.time() + 1
            and item["files"], "Invalid or stale backup receipt")
    # The local verifier checks hashes and database structure without keeping
    # an HTTP request open on an older controller during a long verification.
    directory = ADMIN.parent / "backups" / name
    if directory.is_dir():
        manifest = directory / "manifest.json"
        require(manifest.resolve() == manifest and json.loads(manifest.read_text()) == item,
                "Backup manifest does not match controller receipt")
        receipt = run(verifier, "verify", directory, timeout=900)
        require(receipt.startswith(name + " verified:"), "Local backup verification failed")
    else:
        verified = api("system/backups/" + name + "/verify", {})
        require(verified["id"] == name and verified["files"] == item["files"],
                "State backup verification failed")
    return name


def set_mode(api, node, mode):
    path = "nodes/" + node
    api(path + "/mode", {"mode": mode, "reason": "Rolling native upgrade"})
    def applied():
        actual = api(path)
        return actual["status"] == mode and not actual.get("pendingModeCommandId") and not actual.get("desiredStatus")
    wait(applied, mode + " confirmation for " + node)


def timestamp(value):
    # RFC3339Nano uses variable precision. Normalize for Python 3.8 as well.
    value = re.sub(r"\.(\d+)", lambda m: "." + m[1][:6].ljust(6, "0"), value)
    return datetime.datetime.fromisoformat(value.replace("Z", "+00:00"))


def fresh(current, before, version):
    return (current["agentVersion"] == version and timestamp(current["lastSeenAt"]) > timestamp(before)
            and current["status"] == "cordoned" and not current.get("pendingModeCommandId"))


def confirmed(api, node, before, version):
    return fresh(api("nodes/" + node), before, version)


def local_info(tree, version, commit):
    info = json.loads(run(tree / "bin/xirang-agent", "native-info"))
    require(info["version"] == version and info["commit"] == commit, "Mismatched release build")


def worker(archive, version, commit, expires):
    require(not ADMIN.exists() and time.time() < expires, "Not a managed worker or expired assignment")
    agent = executable("xirang-agent")
    installed = agent_version(agent)
    previous = json.loads(run(agent, "native-info"))["commit"] if installed == version else None
    require(can_replace(installed, previous, version, commit), "Refusing native downgrade or replay")
    tree = archive.parent / "payload"
    unpack(archive, tree)
    local_info(tree, version, commit)
    prepare_mpi(tree)
    require(time.time() < expires, "Expired assignment")
    print("Worker switched to", version, "backup", switch(tree, False, None))
    # The integrated receiver now owns subsequent upgrades.
    legacy = Path("/usr/local/libexec/xirang/native-receiver")
    if legacy.is_file() and legacy.samefile("/proc/%d/exe" % os.getppid()):
        legacy.unlink()


def decide(installed, candidate, consent, interactive_input):
    old, new = numeric(installed), numeric(candidate)
    print("XIRANG", installed, "->", candidate, flush=True)
    require(new >= old, "Refusing downgrade")
    if not consent and interactive_input:
        return input("Upgrade controller and managed nodes? [y/N] ").strip().lower() in ("y", "yes", "是")
    return consent


def distribute(api, node, info, sums, signature, gid):
    plan = STAGE / "plan.json"
    pending = STAGE / "plan.tmp"
    current = api("nodes/" + node)
    data = dict(nodeId=node, architecture=current["architecture"], version=info["version"], commit=info["commit"],
                expires=int(time.time()) + 360, nonce=secrets.token_hex(16),
                checksums=base64.b64encode(sums).decode(), signature=base64.b64encode(signature).decode())
    pending.write_text(json.dumps(data))
    os.chown(pending, 0, gid)
    pending.chmod(0o640)
    os.replace(pending, plan)
    # An agent can report once before the receiver finishes validating the
    # independent supervisors. A rollback must never release the scheduling hold.
    first = None

    def stable():
        nonlocal first
        row = api("nodes/" + node)
        if first is not None:
            require(matches_agent(row, info), "Worker reverted during upgrade " + node)
            return fresh(row, first, info["version"])
        if matches_agent(row, info) and fresh(row, current["lastSeenAt"], info["version"]):
            first = row["lastSeenAt"]
        return False

    try:
        wait(stable, "worker heartbeats " + node, 420)
    finally:
        plan.unlink(missing_ok=True)


def controller(source, archive, consent, interactive_input):
    info = json.loads(run(source / "bin/xirang-agent", "native-info"))
    version, commit = info["version"], info["commit"]
    here, api = online_api()
    current = api("version")
    nodes = {n["id"]: n for n in api("nodes")["items"] if not n.get("removedAt")}
    require(here in nodes and nodes[here].get("controllerActive") and executable("xirangd") and run(executable("xirangd"), "-version") == "XIRANG " + current["version"],
            "Controller identity or executable mismatch")
    require(info["architecture"] == nodes[here]["architecture"] and current["architecture"] == info["architecture"],
            "Incompatible controller architecture")
    if current["version"] == version:
        require(current["commit"] == commit or can_replace(version, current["commit"], version, commit),
                "Different build with the same version")
        if current["commit"] == commit and all(matches_agent(n, info) for n in nodes.values()):
            print("XIRANG", version, "already installed")
            return
    if not decide(current["version"], version, consent, interactive_input):
        print("No change. Use --upgrade for unattended controller upgrades.")
        return
    require(re.fullmatch("[0-9a-f]{40}", commit), "Unversioned build")
    m = api("system/maintenance")
    require(not m["active"] and not m.get("restoring"), "Maintenance already active")
    for node, row in nodes.items():
        require(row["status"] in ("ready", "cordoned") and not row.get("desiredStatus") and not row.get("pendingModeCommandId"),
                "Offline or transitioning node " + node)
        require(row["architecture"] in ("amd64", "arm64") and numeric(row["agentVersion"]) <= numeric(version),
                "Node architecture or version mismatch")
        require(node == here or not row.get("controllerConfigured"), "Standby controller requires coordinated upgrade")
    sums = (archive.parent / "SHA256SUMS").read_bytes()
    signature = (archive.parent / "SHA256SUMS.sig").read_bytes()
    require(0 < len(sums) <= 8192 and len(signature) == 64, "Invalid signed release manifest")
    gid = grp.getgrnam("xirang").gr_gid
    STAGE.mkdir(mode=0o750, exist_ok=True)
    require(STAGE.is_dir() and STAGE.resolve() == STAGE and STAGE.stat().st_uid == 0 and STAGE.stat().st_mode & 0o022 == 0,
            "Untrusted staging directory")
    os.chown(STAGE, 0, gid)
    STAGE.chmod(0o750)
    require(not (STAGE / "plan.json").exists(), "An earlier plan needs operator review")
    with tempfile.TemporaryDirectory(dir="/var/tmp") as root, contextlib.ExitStack() as cleanup:
        temp = Path(root)
        (temp / "sums").write_bytes(sums)
        (temp / "sig").write_bytes(signature)
        run(source / "bin/xirang-agent", "native-verify", temp / "sums", temp / "sig")
        for arch in sorted({n["architecture"] for n in nodes.values()}):
            name = "xirang-%s-linux-%s.tar.gz" % (version, arch)
            dst = STAGE / name
            cleanup.callback(dst.unlink, missing_ok=True)
            verified_copy(archive.parent / name, dst, sums)
            os.chown(dst, 0, gid)
        tree = temp / "release"
        unpack(STAGE / ("xirang-%s-linux-%s.tar.gz" % (version, info["architecture"])), tree)
        local_info(tree, version, commit)
        if current["commit"] != commit or current["version"] != version or not matches_agent(nodes[here], info):
            prepare_mpi(tree)
            print("Verified backup", backup_controller(api, tree / "bin/xirang-maint"), flush=True)
        for node in [here] + sorted(set(nodes) - {here}):
            row = api("nodes/" + node)
            if matches_agent(row, info) and (node != here or current["commit"] == commit and current["version"] == version):
                continue
            require(row["status"] == nodes[node]["status"] and not row.get("desiredStatus")
                    and not row.get("pendingModeCommandId") and not api("system/maintenance")["active"],
                    "Node state changed during upgrade")
            check_work(api, node)
            owned = row["status"] == "ready"
            print("Upgrading", row["name"], flush=True)
            if owned:
                set_mode(api, node, "cordoned")
            # On switch failure, leave the unverified node isolated.
            try:
                check_work(api, node)
            except Exception:
                if owned and not api("system/maintenance")["active"]:
                    set_mode(api, node, "ready")
                raise
            if node == here:
                def ready():
                    active = api("version")
                    return active["version"] == version and active["commit"] == commit and api("nodes/" + here)["id"] == here
                print("Controller backup", switch(tree, True, ready), flush=True)
                wait(lambda: confirmed(api, node, row["lastSeenAt"], version)
                     and matches_agent(api("nodes/" + node), info), "controller agent heartbeat")
            else:
                distribute(api, node, info, sums, signature, gid)
            if owned:
                require(not api("system/maintenance")["active"], "Maintenance started during upgrade")
                set_mode(api, node, "ready")
            print("Verified", row["name"], version, flush=True)
        final = {r["id"]: r for r in api("nodes")["items"] if not r.get("removedAt")}
        require(final.keys() == nodes.keys() and all(n["agentVersion"] == version and n["status"] == nodes[k]["status"]
                                                    for k, n in final.items()), "Cluster changed during upgrade")


def prepare_receiver(source):
    """Only needed once on pre-1.6.4 workers. Never restart the enrolled agent here."""
    require(not ADMIN.exists() and (STATE / "state.json").is_file(), "Not an enrolled worker")
    existing = agent_version(executable("xirang-agent"))
    require(numeric(existing) < (1, 6, 4), "Native receiver already integrated")
    client = source / "bin/xirang-agent"
    require(numeric(agent_version(client)) >= (1, 6, 4), "Receiver not supported")
    directory = Path("/usr/local/libexec/xirang")
    if not directory.parent.exists():
        directory.parent.mkdir()
        directory.parent.chmod(0o755)
    directory.mkdir(exist_ok=True)
    require(directory.resolve() == directory and directory.stat().st_uid == 0 and not directory.stat().st_mode & 0o022,
            "Untrusted receiver directory")
    receiver = directory / "native-receiver"
    replace(client, receiver)
    units = source / "deploy/systemd"
    service = "xirang-native-update.service"
    timer = "xirang-native-update.timer"
    with tempfile.TemporaryDirectory() as tmp:
        override = Path(tmp) / service
        override.write_text((units / service).read_text().replace("/usr/local/bin/xirang-agent", str(receiver)))
        override.chmod(0o644)
        replace(override, UNITS / service)
    replace(units / timer, UNITS / timer)
    run("systemctl", "daemon-reload")
    run("systemctl", "enable", "--now", timer)
    print("Receiver ready. Installed agent stays at", existing)


def main(args):
    require(os.geteuid() == 0, "Native upgrades require root")
    os.umask(0o077)
    with open("/run/xirang-native.lock", "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if args[0] == "prepare":
            prepare_receiver(Path(args[1]))
        elif args[0] == "worker":
            worker(Path(args[1]), args[2], args[3], int(args[4]))
        elif args[0] == "controller":
            controller(Path(args[1]), Path(args[2]), args[3] == "1", args[4] != "1" and sys.stdin.isatty())
        else:
            raise RuntimeError("Unknown native upgrade role")


if __name__ == "__main__":
    main(sys.argv[1:])
