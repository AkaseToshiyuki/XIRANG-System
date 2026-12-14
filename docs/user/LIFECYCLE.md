# From a new host to rolling upgrades

[English](LIFECYCLE.md) | [简体中文](LIFECYCLE.zh-CN.md) · [Field guide](FIELD_GUIDE.md) · [Installer reference](DEPLOYMENT.md) · [Operations](OPERATIONS.md)

## Select roles first

| Role | Prepare | Verify |
|---|---|---|
| Controller | Persistent storage, recoverable backup, stable service address and synchronized clock | HTTPS, administrator login, local Agent |
| Compute | AMD64 or ARM64 Linux, cgroup v2 and controllers for native execution | CPU architecture, devices, volumes, queues |
| Interactive compute | systemd 254 or later, delegation, SSH policy and managed identities | Regular user login and release after exit |
| Build | Dedicated account, toolchain, shared build workspace and Landlock ABI 3 or later | Ready builder and target architecture |
| Storage | Local source, NFS server and export utilities, client mount support | Source export, client and personal submounts |

Inspect `uname -m`, `systemctl --version`, `cat /sys/fs/cgroup/cgroup.controllers`, `df -h /var/lib /var/tmp` and `date -u`. Adapt service commands on OpenRC. Older systems can offer a subset of roles. Keep interactive access disabled without `DelegateSubgroup`. On an enrolled storage-only host, `sudo xirang-agent sync-compute-accounts --state-dir=/var/lib/xirang-agent --storage-only` provisions storage without enabling compute logins.

Allow management traffic only on trusted networks. Review TCP 8899 for controller HTTPS, 8444 for Agent communication, temporary 8844 for pending enrollment, plus site-specific SSH, NFS and bidirectional MPI rules. Reserve space for downloads, extraction, a state snapshot and rollback copies.

## Obtain and verify the release

For public packages, obtain the release verification file through a separate trusted channel from your administrator. Use only the Ed25519 verification key in PEM format. The installer and update receivers pin its file SHA-256. Preserve line endings including the final newline. Set the variable to the verified file and provision every host before installation and rolling updates.

```sh
test -f "$VERIFIER_FILE" &&
  sudo install -D -o root -g root -m 0644 "$VERIFIER_FILE" /etc/xirang/release-signing.pub
sudo sha256sum /etc/xirang/release-signing.pub
./install.sh --help
```

Use a regular file for the verifier. The system installer uses its existing sudo access to read it when the configuration directory has mode `0750`. Staging with `--destdir` runs as the current user and requires a readable verifier for signed packages.

For one local archive you can instead use a digest verified through an independent channel. A checksum downloaded with the package cannot establish trust by itself. Signed updates still require the verification file on each host.

```sh
./install.sh --archive "$ARCHIVE" --sha256 "${TRUSTED_SHA256:?}"
```

## First installation

1. Run `./install.sh --version 1.7.0` from this release on the new controller. Choose controller, verify the listen address and storage destination, and protect the initial credentials and CA. `--non-interactive` installs files and skips the role wizard.
2. Verify the console certificate. Finish first sign-in, check the local Agent, and locate the primary workspace and Build. Configure a group, runtime and concurrency ceilings and a default queue.
3. Use the same installer on each new machine and choose managed node. Use a single-use enrollment token or enter the target address in the console and approve with the one-time code shown on that host. Verify the identity and certificate, set the label and roles and restrict volume scope.
4. Observe increasing heartbeats. Check software availability, shared and personal directories, Journal delivery and a job as an ordinary member. Follow the [parallel job guide](PARALLEL.md) to establish cross-host operation separately.

## Choose the update path

- For compatible console assets, place the signed console package in the configured staging directory. Check the target controller commit and preview before activation. Keep the previous console for rollback.
- For executables use a single systemd controller with Python 3.8 or later and standard paths. Follow the separate active/passive procedure in Operations for a controller pair. Inventory members, versions, active work, cordons and backups. Wait for batch jobs and builds to finish. Record existing terminals.
- On workers on 1.6.3 or earlier, first run `sudo sh install.sh --archive "$ARCHIVE" --prepare-updater` with the appropriate architecture. Check `xirang-native-update.timer` and preserve enrollment.
- Put original archives for all required architectures beside their matching `SHA256SUMS` and `SHA256SUMS.sig`. Run `sudo sh install.sh --archive "$ARCHIVE"` on the controller with its own architecture. Review the versions and explicitly consent. Use `--upgrade` for unattended consent. Pressing Enter declines.
- The installer verifies a backup, switches the controller and updates workers in sequence. Connections can briefly drop. Do not start a second upgrade. Reconnect and check version, commit, successive heartbeats, mounts and recent events on each host. Compare pre-existing terminal processes and cordons.

## If interrupted

Inspect `systemctl status xirang-agent`, `journalctl -u xirang-native-update -n 80` and the controller’s `journalctl -u xirangd -n 80`. Determine whether a snapshot or switch is still in progress. Resolve plan expiry, dependencies, storage, certificate or signature errors. Once no upgrade is active, retry the identical signed release to catch up remaining nodes. Keep unhealthy nodes cordoned. Inspect `/var/backups/xirang-switch-*`. Restoring executables and restoring state are separate decisions. Stop writers and verify the recovery point before an [offline state restore](OPERATIONS.md).
