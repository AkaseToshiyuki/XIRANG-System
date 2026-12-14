# Deploying XIRANG

[English](DEPLOYMENT.md) | [简体中文](DEPLOYMENT.zh-CN.md)

[By role](FIELD_GUIDE.md) · [First install and upgrades](LIFECYCLE.md) · [Software, arrays and MPI](PARALLEL.md)

Applies to XIRANG **1.7.0**.

This guide installs a prebuilt native release. A container runtime is not
required.

The controller systemd units allow `AF_NETLINK` for route inspection used by
SSH, file access and the shared network-path policy. Existing installations
using a custom unit must retain that address family when upgrading; this does
not grant `CAP_NET_ADMIN` or change host routes.

## Supported hosts

- Linux on AMD64 or ARM64
- systemd or OpenRC
- apt, dnf, yum, zypper, pacman, apk, xbps, or Portage
- TCP `8899` for the Web console and management API
- TCP `8444` for controller-to-Agent communication
- TCP `8844` temporarily when an Agent waits for Web approval

Release executables are built with `CGO_ENABLED=0` for baseline AMD64 and
ARM64 processors. They need no Go installation or dynamic libc loader. The
controller's TLS and authenticated API and its local Agent enrollment were
verified on Debian 11 with Linux 5.10 on an AMD64 CPU without AVX. Native builds
still require enabled Landlock ABI 3 or newer (Linux 6.2+), and other features
depend on their kernel and service prerequisites.

Limit these ports to trusted cluster networks with the host firewall.

## Guided installation

```bash
git clone https://github.com/AkaseToshiyuki/XIRANG-System.git
cd XIRANG-System
./install.sh
```

The installer:

1. checks the Linux architecture and service manager;
2. installs missing host tools with the detected package manager;
3. requests system privileges through the standard `sudo` prompt;
4. downloads the matching GitHub Release package;
5. verifies the release `SHA256SUMS` signature, then the package against it;
6. enables an existing NTP client or installs Chrony and confirms synchronization;
7. installs services and starts the controller/node setup wizard.

The script never reads, stores, or uploads a sudo password. Only the local
`sudo` program handles it.
An existing Agent enrollment is preserved on reinstall. Use
`--non-interactive` to install package files without running guided setup.

The package manager receives only the packages that supply missing required
tools. Offline archives use no `curl` or JSON reader. Online downloads use
`curl` and either `jq` or an existing Python 3 standard library. An HTTPS trust
store that already works is reused. Use `--skip-dependencies` with an archive
if the host must avoid package repositories entirely. With `--destdir`, the
installer only checks tools required for the chosen download, verification and
staging path.

Running nodes need SSH, an NFS client, and an `ip` with JSON route output plus
`ping` for source-bound path probes. Storage nodes also need the NFS server
tools. Set `XIRANG_NFS_CLIENT_ONLY=1` on client-only nodes. The guided controller
setup uses `flock` for SSH key creation and `findmnt` to identify the shared
storage filesystem. Both tools are provided by util-linux on Ubuntu and Debian.
Choose the controller role to initialize the default share and its bundled job
files. The worker role leaves the mountpoint available for the controller's NFS export.
`lspci` is optional for descriptive PCI device names. Temperature collection
does not require the `sensors` command.

Reliable wall-clock synchronization is required for mTLS certificate validity,
OIDC sessions, telemetry ordering, and accounting. Ordinary NTP is sufficient;
PTP is not required. In an intentionally offline staging environment, use
`--allow-unsynchronized-clock` to continue with a warning, then synchronize the
host before enrollment. `--skip-dependencies` never silently disables this check.

The systemd controller and Agent units also start after `time-sync.target`.
When `systemd-timesyncd` is active, the native installer enables
`systemd-time-wait-sync.service` for subsequent boots. With Chrony or another NTP
provider, configure its equivalent synchronization wait service before
`time-sync.target`; ordering after the target alone does not confirm a valid
clock. A host without an available time source may wait before starting XIRANG.
If a running controller's clock moves backwards before its cached server
certificate's validity window, it reissues that leaf certificate on the next TLS
handshake using the existing cluster CA.

## Select a release or local package

Install a specific release:

```bash
./install.sh --version RELEASE_TAG
```

The installer defaults to the public repository. For access to a private
release, set `GH_TOKEN` or `GITHUB_TOKEN` in the environment and pass the
authorized repository as `--repo OWNER/REPO`.

```bash
./install.sh --repo OWNER/REPO --version 1.7.0
```

To pin a rebuild, use its full release tag. The example above installs product version 1.7.0.

Install a downloaded package. The installer reads `SHA256SUMS` and
`SHA256SUMS.sig` from the same directory:

```bash
./install.sh --archive ~/Downloads/xirang-1.7.0-linux-amd64.tar.gz
```

If no checksum file is present, supply a trusted SHA-256 value:

```bash
./install.sh \
  --archive ~/Downloads/xirang-1.7.0-linux-amd64.tar.gz \
  --sha256 EXPECTED_SHA256
```

## How a release is trusted

Every release publishes `SHA256SUMS.sig`, an Ed25519 signature over the checksum
manifest. The installer verifies it against the trusted release verification key described in
[the installation guide](LIFECYCLE.md) before it reads a single checksum, and refuses to continue when the
signature is absent or does not match.

The checksum alone cannot establish trust, because the package and the manifest
arrive over the same channel from the same GitHub Release: whoever can replace
one can replace the other. The signature is what makes a substituted release
detectable, because producing it requires the private key, which never leaves
the release workflow.

The installer uses `openssl pkeyutl -rawin` when available. On older systems
it can use an existing Python 3 standard library and an Ed25519-capable system
`libcrypto`, including OpenSSL 1.1.1. Both paths validate the original signed
manifest bytes before any archive code can run.

Passing `--sha256` establishes the same trust out of band — you assert a digest
you already have — and therefore replaces the signature check. For offline
signature verification, bring the archive, `SHA256SUMS`, and `SHA256SUMS.sig`
from the same release.

## Initialize a controller

Choose `controller` in the wizard and enter an IP address reachable from the
managed nodes. The installer starts the controller, enrolls its local Agent, and
prints the Web address.

Open `https://CONTROLLER_IP:8899` and enter the installation credential from `/var/lib/xirang/setup.token` to create the first administrator account.
The emergency bootstrap token is stored at `/var/lib/xirang/admin.token` with
restricted file permissions. Use Web accounts and scoped API tokens for normal
operation.

## Initialize a managed node

Choose `node`, then one enrollment method:

- `direct` — enter the controller IP and a cluster join token.
- `wait` — the Agent listens on `8844`; enter the node IP on the controller's
  Nodes page, check its identity, enter the one-time pairing code printed by the
  installer, and approve it. If the terminal output is no longer available, read
  the code from the `xirang-agent` service log on that node.

After enrollment, the Agent reports hardware and interfaces and probes available
paths to known cluster nodes.

### Verify a newly enrolled node

1. Confirm that the controller shows the node as ready, check its roles and set
   its management address and SSH user. On systemd hosts the wizard checks Agent
   startup, boot enablement, and both the account and update timers. Check
   connectivity from the controller separately.
2. From a trusted console on the node, run
   `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub -E sha256` and compare the
   fingerprint with the wizard output. Copy that **public** key to the controller
   as `node-host.pub`. On the controller, set
   `NODE_IP` to the registered management IP and `HOST_FINGERPRINT` to the full
   `SHA256:…` fingerprint from the trusted console. Run

   ```sh
   sudo -u xirang -- /usr/local/bin/xirang-pin-node-host \
     --address "$NODE_IP" --fingerprint "$HOST_FINGERPRINT" < node-host.pub
   ```

   If the controller lacks this tool, run `deploy/install/pin-node-host.py`
   from a verified release containing the helper as `xirang` with `/usr/bin/python3 -I`.
   The helper supports Ed25519 host keys on the default SSH port. For a custom
   trust file, pass `--known-hosts` with the controller's `--terminal-known-hosts`
   path. Rechecking the same key is safe. If an existing key conflicts, verify
   the machine's identity and any key rotation before proceeding.
3. Review mount scopes in Shared storage. Dynamic all-node volumes include new
   nodes automatically. For a primary volume restricted to selected nodes, append
   the new node only if authorized and retain the previous selection. Build follows
   the primary volume. After account sync, check personal directories and Build
   from a compute terminal.

## Accounts and service identities

XIRANG Web accounts are control-plane identities. With automatic compute accounts
enabled, nodes provision restricted Linux accounts with the `XIRANG-` prefix from
the controller roster for authorized compute terminals and personal storage.
The administrator may
select a default user group for future registrations in Identity management, or
leave the default unset.

Compute terminals use the XIRANG account password. Administrator SSH uses the
target node's SSH username and password. Both require trusted host keys in the
controller's `--terminal-known-hosts` file.
The legacy Agent PTY identity `xirang-operator` is not used by the browser SSH path. Native assignments
receive temporary numeric UIDs from `200000-265535` by default; these identities
exist only while work is active and are not written to `/etc/passwd`. The range can
be changed with `--executor-task-uid-min` and `--executor-task-uid-max`, but it must
not overlap local, LDAP, or NFS identities.

The Agent itself remains a privileged, structured broker because it must manage
cgroups, devices, mounts, and hardware telemetry. It does not pass that privilege
to Web terminals or workload executables.

## Shared-path service permissions

Exporting an existing directory preserves its host owner, owning group, and
local users' effective access. XIRANG adds a POSIX access ACL for the task group
instead of taking ownership or forcing mode `0770`. Existing masked ACL entries
keep their effective permissions; default ACLs and descendant files are unchanged.
New export roots are host-readable/traversable (`0755` plus the cluster ACL).
POSIX ACLs are used to add cluster access while preserving host permissions.
On a filesystem without POSIX ACL support, an existing directory is accepted
only when its Unix mode already grants full access to both the task identity
and task group. Insufficient access fails without chmod or chown of host data.
New directories created by XIRANG retain task ownership and group access even
under a restrictive service umask. NFS continues to use `all_squash` with the
task identity.

Installation uses the same permission-preserving preparation for the default
share. Existing mount-parent permissions are also preserved. Administrators must
provide traversal through any private parent directories. Directory access does
not override an individual file's permissions or grant every local user write
access. See [recovery of older shared directories](OPERATIONS.md#shared-directory-host-access)
for directories whose original metadata was already overwritten by an older version.

On systemd hosts, XIRANG grants services write access only to exact shared paths,
not all of `/srv`, `/shared`, or `/mnt`. The privileged mount helper maintains
the allowlist in `/etc/xirang/shared-write-paths.d` and generates service
drop-ins when a shared space is mounted or removed. Export-source operations
remain confined to the privileged helper; tagged `/etc/fstab` mounts are
imported during an upgrade.

The default `/srv/xirang/XirangShare` path is authorized before first startup.
After changing another shared path, restart the affected service during a
maintenance window so its systemd mount namespace receives the new policy.
Drain running jobs before restarting an Agent.

The primary share and its managed Build volume are protected from unsharing.
The `-default-shared-space=false` controller flag disables automatic creation
of the built-in share. Existing primary volumes retain deletion protection.
Administrators can manage each volume's capacity limit on the Shared storage
page when the source filesystem supports project quotas.

For a migrated Build directory that inherits the primary volume’s filesystem project, both volumes share one limit. Use **Set shared limit** on Build to edit the primary volume’s limit. An independent Build project has its own limit.

For a NAS-backed source, mount the remote filesystem at the exact source path
before registering it. Configure persistent mounting and systemd dependencies
so XIRANG cannot start against the empty local mountpoint. A mounted NFS source
gets a stable explicit `fsid` and the `mountpoint` export guard. Reexported NFS
has [kernel locking and filehandle limitations](https://www.kernel.org/doc/html/latest/filesystems/nfs/reexport.html);
successful local file operations do not establish downstream workload or lock
support. Preserve numeric identities on the NAS and verify permissions using
the actual task account. Filesystem project quotas remain unavailable where
the NAS does not expose the required local quota interface.

Shared mount/export control requires matching upgraded endpoints and the explicit
Agent flag `-shared-mount-control` (root/systemd only, disabled by default). It uses
the mTLS stream and a fixed, time-bounded host service, outside the Agent's private
mount namespace. Keep existing environment flags when enabling it. No automatic
SSH fallback is available. Existing mounts remain when the capability is disabled.

File data and capacity reads still use the controller's SSH key and configured
management account. New interactive installations enumerate only the `stats`,
`file-list`, `file-read`, `file-write`, `file-mkdir`, `file-rename` and `file-delete`
helper actions in sudoers. Migrate old `mount-helper *` rules explicitly; validate
with `visudo -cf` and preload verified host keys. This account remains privileged
and trusted; API ownership checks are not a direct NFS/SSH tenant boundary.
See [shared storage](USAGE.md#configure-shared-storage) for rollout and failure
semantics. Removing the new flag is necessary before an Agent binary rollback;
file-only sudo rules intentionally do not restore legacy SSH mount mutation.

When promoting an enrolled worker to a storage source, install the controller's
public key for the node's configured SSH user. Verify the node's SSH host key
and enrollment ID first. Read the public-key fingerprint on the controller with
`ssh-keygen -lf /var/lib/xirang/ssh/id_ed25519.pub -E sha256`. After upgrading the
source Agent, run the following command there from the extracted release:

```sh
sudo /usr/bin/python3 -I deploy/install/provision-file-access.py \
  --node-id "$NODE_ID" --ssh-user "$SSH_USER" --fingerprint "$CONTROLLER_FINGERPRINT" \
  < controller.pub
```

Supply the controller's public key as `controller.pub`. The command checks the local
node ID, installs a forced file-only SSH command and enumerates the seven sudo actions
above. It preserves other keys and reports an error if the same key already has
different permissions. Verify directory listing and capacity from the controller after export.

## Check services

systemd:

```bash
sudo systemctl status xirangd
sudo systemctl status xirang-agent
sudo journalctl -u xirangd -u xirang-agent --since today
```

OpenRC:

```bash
sudo rc-service xirangd status
sudo rc-service xirang-agent status
```

The initialized controller runs `xirangd` and `xirang-agent`. Managed nodes start
only `xirang-agent`, so they expose no Web service by default. Assigning the
management role later enables an Agent-owned panel relay on that node's port
`8899`; removing the role stops it.

## Troubleshooting

- **Release download fails** — verify access to GitHub Releases and retry.
- **No matching asset** — the Release must contain
  `xirang-<version>-linux-<amd64|arm64>.tar.gz` and `SHA256SUMS`.
- **Web console is unreachable** — check `xirangd`, the firewall, and the
  controller IP entered during setup.
- **Enrollment fails** — check ports `8444`/`8844`, host time, and the displayed
  certificate fingerprint.
- **Clock synchronization fails** — verify DNS and UDP `123` access to the NTP
  source, then inspect `timedatectl status` or `chronyc tracking`. Use the bypass
  only for offline staging, never as a permanent cluster configuration.
- **GPU data is absent** — install the vendor driver and management utility,
  such as `nvidia-smi`. XIRANG does not install or replace GPU kernel drivers.
