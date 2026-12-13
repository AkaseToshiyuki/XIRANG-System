# Operating XIRANG

[English](OPERATIONS.md) | [简体中文](OPERATIONS.zh-CN.md)

[By role](FIELD_GUIDE.md) · [First install and upgrades](LIFECYCLE.md) · [Software, arrays and MPI](PARALLEL.md)

Applies to XIRANG **1.7.0**.

This runbook covers backups, recovery, upgrades, and rollback. Perform disruptive
steps during a maintenance window and keep recovery points on storage independent
from the controller.

## Draining the cluster

Under **Cluster settings → Maintenance**, select **Enter maintenance** and confirm both dialogs. New submissions are blocked immediately. The controller cancels XIRANG jobs, compute terminals and native builds. Wait for **Maintenance · nodes drained** before using the node power controls on the same page. An offline node remains pending until its Agent confirms it has drained.

After maintenance, choose **Exit maintenance**. Nodes previously cordoned or draining keep their original scheduling mode. Submit a new job to repeat canceled work.

## Live Web console updates

An administrator can activate or roll back a signed Web console on a standalone
controller under **Cluster settings → Web updates**. New and refreshed pages
use the selected release. Existing pages keep their loaded JavaScript and can
still fetch the previous release's lazy-loaded assets. The switch runs in the
existing controller process, so scheduling, Agent streams, terminal connections,
and shared mounts continue through this operation.

Enable the feature when installing or upgrading the controller by setting
`-web-console-update-source=/etc/xirang/web-updates` in `XIRANGD_ARGS`. The
source directory must be managed by the host administrator and readable by
`xirangd`. Once enabled, stage the operator-approved `candidate.zip` there by
renaming a complete file into place on the same filesystem. The controller
checks the release signature, file hashes, and the exact running controller
commit declared in the signed bundle. Refresh the Web updates status and confirm
the displayed candidate. Rollback can restore the previous release, including
the originally installed console after the first switch.

The controller stores verified releases and the current selection under its
data directory, scoped by controller commit. It retains up to four signed
releases per controller build. A fifth distinct release is refused so an
existing page can still load any retained asset. Switches record the actor,
release IDs and revision in the controller log. The current revision detects
stale confirmations and a replaced candidate must be confirmed again.

This operation covers static Web files. Replacing a controller or Agent
binary, changing systemd units, or migrating state still follows the software
upgrade procedure. The feature is disabled in standby and PostgreSQL
active/passive configurations.

## Backup and verification

Create, list, and verify an online recovery point:

```bash
xirangctl backup-create
xirangctl backups
xirangctl backup-verify BACKUP_ID
```

A recovery point contains transaction-consistent snapshots of the control,
telemetry, topology, flow, and alert databases plus a SHA-256 manifest. Copy the
completed directory away from the controller and apply a retention policy.

## Offline restore

Stop every controller that can access the state before restoring:

```bash
sudo systemctl stop xirangd xirangd-standby
sudo xirang-maint verify /var/lib/xirang/backups/BACKUP_ID
sudo xirang-maint restore /var/lib/xirang/backups/BACKUP_ID /var/lib/xirang
sudo systemctl start xirangd
```

The maintenance tool verifies hashes and bbolt structure, refuses to overwrite a
database that is still locked, and preserves replaced files in a rollback directory.
Verify `/readyz`, `/api/v1/version`, Agent reconnection, queue reservations, and a
read-only Web session after recovery.

## PostgreSQL active/passive deployments

Configure exactly one primary and one backup against the same TLS-protected
PostgreSQL DSN and namespace. Install the full controller/Web bundle on both,
assign their management responsibilities under **Node status**, and retain their
node IDs. Add these settings to the respective protected controller environment:

```bash
# Primary, in XIRANGD_ARGS (retain the existing listen/TLS/execution settings):
-controller-role=primary -controller-node-id=PRIMARY_NODE_ID \
-external-state-dsn=POSTGRESQL_URL -external-state-namespace=CLUSTER_NAMESPACE
# Backup:
-controller-role=backup -controller-node-id=BACKUP_NODE_ID \
-external-state-dsn=POSTGRESQL_URL -external-state-namespace=CLUSTER_NAMESPACE
```

Both services stay running. The passive controller waits without opening panel or
Agent ports. PostgreSQL expires an inactive leadership session after eight seconds;
the live process checks it every second and before HTTP/Agent messages. On primary
failure the backup acquires the same exclusive state lock and restores committed
state before listening. A returning primary requests handback; after 15 continuous
seconds (adjustable with `-controller-failback-delay`), the backup shuts down and
releases the lock, then returns to waiting. Never use a node heartbeat alone to
elect another controller.

Provide a stable TLS endpoint for both HTTPS `8899` and Agent gRPC `8444`, routed
only to the currently ready controller. Configure this endpoint at Agent enrollment;
a fixed address of the failed host cannot reach the backup by itself. The database
must remain reachable when either management host fails. XIRANG does not install
PostgreSQL, a VIP, load balancer, or replicate local directories automatically.
Do not use two independent local bbolt databases for cross-host takeover.

A namespace persists its two node assignments and trust digest. Duplicate roles,
a third node, mismatched trust material and unassigned controllers are rejected.
To replace a retired controller identity, stop both controllers, back up PostgreSQL,
and have the database administrator remove only that namespace's retired member
row from `xirang_controller_members`; restart with the new enrolled node ID. Never
edit these assignments while either controller is running. During migration, stop
legacy controllers before activating the pair; keep the original CA and import a
verified control-state image using `xirang-maint import-postgresql` as applicable.

Import an existing verified offline backup before starting either paired controller:

```bash
xirang-maint import-postgresql /path/to/verified-backup /etc/xirang/postgresql.dsn CLUSTER_NAMESPACE
```

The DSN file must be owner-only. Import checks the full backup and refuses an
existing namespace. Restore local observation databases and provision PKI separately.

Provision the same protected `pki/` CA/key material on each controller before
failover, with server certificates covering the stable client endpoint. Keep its
backup separate from application database snapshots. PostgreSQL replication does
not replicate CA keys or host-local credentials; a fresh independent CA would
break the trust established at Agent enrollment. Keep administrator authentication
and any configured signing/Webhook secrets consistent through an explicit secure
provisioning process. Verify failover with the original CA; do not disable TLS
verification to make the check pass.

XIRANG recovery points protect the application-level database image. Also take a
native PostgreSQL backup, store its checksum separately, and test its restoration
into a separate database. Stop both controllers before replacing an existing
namespace.

The management role does not start a relay. Only elected `xirangd` serves the panel;
passive nodes report installation state. Independent local observation databases,
SSH keys, artifact paths and site services still need consistent provisioning.

## Numerical history with Prometheus

The authenticated `/api/v1/metrics` endpoint exposes node scheduling capacity,
resource use, network counters and available CPU/GPU readings. Since 1.4.1,
generated API tokens allow only one authentication. For repeated scrapes, use a
managed OIDC credential with the **viewer** role, or exchange an unused viewer token
via `POST /api/v1/auth/token` with JSON `{"token":"..."}` and store the returned
session secret in the protected credentials file. The session expires within twelve
hours or at the source token's earlier expiry; arrange replacement before that time.
Do not put a raw one-use token into a recurring scrape configuration. The credentials
file must be readable only by the monitoring identity. Use the controller CA and a
hostname in its certificate.
Adapt [the scrape example](../../examples/prometheus/xirang.yml), then validate it
with `promtool check config /etc/prometheus/prometheus.yml`.

On AMD k10temp, `xirang_node_cpu_temperature_celsius` and CPU temperature email rules use physical channels such as Tdie. The separate `xirang_node_cpu_control_temperature_degrees` gauge records Tctl for fan control. A control-only node shows Tctl in the console and has no physical CPU temperature gauge. [Linux k10temp documentation](https://docs.kernel.org/hwmon/k10temp.html)

Choose explicit storage limits when starting your Prometheus service, for example
`--storage.tsdb.retention.time=30d --storage.tsdb.retention.size=5GB`, and bind its
query interface to loopback unless separately secured. The first reached limit
controls retention, so 30 days is not guaranteed if the size limit fills earlier.
Plan independent backup and free-disk monitoring; this service is not installed
or configured automatically by XIRANG.

Useful queries include `xirang_node_used_cpu_cores`,
`time() - xirang_node_observation_received_timestamp_seconds`, and
`xirang_node_observation_fresh == 0`. Graph a time range in Prometheus to inspect
retained samples. Usage/sensor series disappear when the underlying observation
or receipt is missing, future-dated or older than 180 seconds. Configured capacity
may remain present. `up{job="xirang"} == 0` indicates a failed scrape, including
authentication or controller storage failure, rather than zero resource use.

Scrapes do not replay missed samples, replicate system logs, or prove sensor
accuracy. The source timestamps distinguish repeated observations from new ones.
Same-host Prometheus is not independent high availability. For syntax and storage
options, see the [Prometheus configuration reference](https://prometheus.io/docs/prometheus/latest/configuration/configuration/)
and [storage guidance](https://prometheus.io/docs/prometheus/latest/storage/).

## Host event queue

The Agent state directory contains `health-outbox.db`, protected with mode 0600.
Budget disk space beyond its 16 MiB payload bound for bbolt pages and indexes.
Watch the node health sources for queue write/read failures, journal cursor gaps
and cumulative eviction counts. A full or inaccessible state filesystem prevents
safe cursor advancement. Restore capacity/access and let the Agent retry; do not
clear the database to hide a warning. Source journal/SEL retention can still lose
records before capture, and the controller's bounded event list is not an archive.

Upgrade both endpoints to enable `host-event-outbox-v1`. An older controller cannot
acknowledge the new queue. Preserve the database during rollback or backup, stopping
the Agent before a file copy. Do not copy a node's database to another node or
reuse it after enrollment changes the node ID. Preserve and explicitly retire the
old database before re-enrollment; automatic deletion would discard evidence.

## Upgrade

### Rolling upgrade with one controller

Use the new installer on Linux with systemd, Python 3.8 or later, standard state directories and stable three-part versions. For offline upgrades keep the original tar.gz archives for all required architectures beside `SHA256SUMS` and `SHA256SUMS.sig`. When starting the unpacked installer, retain the matching archive next to the extracted directory.

On workers running 1.6.3 or earlier, run `sudo sh install.sh --archive ./xirang-1.7.0-linux-amd64.tar.gz --prepare-updater` once with the appropriate architecture. This installs the receiver while leaving the enrolled Agent running. New installations start the receiver alongside the Agent.

The installer checks the backup manifest and verifies database integrity locally for the default backup directory. If a legacy controller drops the response during a long snapshot, the installer accepts only one fresh inventory entry and verifies it before switching. Ambiguous results stop the upgrade.

On the controller run `sudo sh install.sh --archive ./xirang-1.7.0-linux-amd64.tar.gz`. Review the versions and enter y. Enter and unattended runs decline by default. Use `--upgrade` for explicit unattended consent. The installer verifies a state backup, cordons the node being updated, switches the controller first and assigns a time-limited plan to one worker at a time. Each worker authenticates to the controller with its enrolled certificate and verifies its architecture-specific signed package before switching. The controller waits for two distinct, increasing target-version heartbeats from each worker and preserves pre-existing cordons. The receiver checks independent terminal PIDs, invocation IDs and dependency sets regardless of display order. When the controller and local agent are already current, a retry only distributes to lagging workers and skips a redundant controller backup.

No OS reboot or cluster maintenance is required. The controller service switch can interrupt HTTP and terminal connections briefly. Reconnect if needed. Active batch assignments, builds, offline nodes or incomplete legacy work listings can block the switch. Do not force-stop work. Inspect `journalctl -u xirang-native-update`, versions, mounts and log collection. Check backups in `/var/backups/xirang-switch-*` and retry the same release after diagnosing a partial upgrade. After an interruption check for a running installer or an outstanding plan first. Failed nodes can remain cordoned until an operator checks and re-enables them. The installer never automatically restores the database.

### Active/passive controllers

1. Verify the release archive against `SHA256SUMS` and create a recovery point.
2. Upgrade the passive controller first.
3. Stop the active controller and let the upgraded passive acquire leadership.
4. Verify readiness, version, Agent reconnection, reservations, and Web access.
5. Upgrade the former active controller and return it as the passive.
6. Upgrade Agents gradually; drain a node before a restart if work is active.

Do not bypass a schema-version error or run incompatible controllers against one
PostgreSQL namespace. On systemd hosts, inspect
`/etc/xirang/shared-write-paths.d` after upgrade; restart affected services so exact
shared-path permissions take effect.

Rotate build-signing keys separately: deploy the new public key to Agents, activate
the new signing key, and remove the old trust key only after old compiled outputs
are no longer scheduled.

## Shared-directory host access

Older export helpers and installers changed the export root to
`xirang-task:xirang-task` with mode `0770`. Upgrading prevents this overwrite,
but cannot reconstruct the original owner, group, or ACL. Restore those from a
known backup or an administrator-approved policy on the storage host, then run
the updated helper to grant cluster access without replacing that policy:

```bash
sudo /usr/local/bin/xirang-agent mount-helper prepare share_default /srv/xirang/XirangShare
getfacl -p /srv/xirang/XirangShare
```

For a site policy that explicitly permits every local user to list and traverse
the shared root, back up its ACL first, then grant only that access:

```bash
umask 077
sudo getfacl -p /srv/xirang/XirangShare > shared-root.before.acl
sudo setfacl -n -m o::r-x /srv/xirang/XirangShare
```

Use the actual source path for a custom share. This command neither grants
world write access nor rewrites descendant permissions. A named-user ACL may
still restrict that user; check it with `getfacl`. Host groups that need write
access should receive an explicit site ACL. ACL masks affect named users and
groups together; review effective permissions when changing a mask. See the
[ACL tool documentation](https://man7.org/linux/man-pages/man1/setfacl.1.html).
Do not recursively chown or chmod a shared tree to repair its root.
Existing per-file and default ACLs still govern shared content, including
files created through the Web interface. Upgrading alone does not republish
already active exports; use `prepare` after restoring their host policy.

To undo the explicit ACL change, run `sudo setfacl --restore=shared-root.before.acl`
before making other metadata changes, then recheck host and cluster access.

## Rollback

Stop all controllers, restore the recovery point created by the old version, install
the matching old native package, and start one controller. Confirm cluster state
before starting a standby or upgrading Agents again.

## Enable personal directories on an existing share

Prepare the private directories on the source node of the additional share. The preparation command supports a dedicated ext4 filesystem with kernel user and project quotas enabled and an existing XIRANG quota project on the registered directory. Pause writes to this volume and keep a current controller backup. For a nonempty volume, run the following on a trusted host with access to the verified backup and a view of the original directory. Review file ownership, unresolved entries and hashes.

```sh
xirang-maint plan-owner-storage <verified-backup-directory> <share-id> <local-view-of-original-directory> > owner-plan.json
```

Run the following as root on the source node. Generate a fresh 32-character lowercase hexadecimal generation and reuse it on retries. Supply the reviewed root-only plan for a nonempty volume. An empty volume can omit the last argument.

```sh
xirang-maint prepare-owner-storage <share-id> <registered-source-path> <backing-filesystem-mount> <generation> [owner-plan.json]
```

After the command reports `readyToAttach`, open Shared storage, select Enable personal directories on the volume, and enter its generation. Once target nodes confirm their mounts, users can access their username directory on each volume and the corresponding volume link in their compute terminal home. Original files remain at their original paths. If ownership is unresolved or source contents change, review ownership and regenerate the plan.

For a nonempty volume, the original and the personal copy use the same filesystem and project quota. Reserve enough free space under both limits for the copy. After activation, personal storage is metered from the personal directories. Before detaching, pause writes and back up any post-activation changes. Detaching restores the legacy directory view. New files stay in the personal area and need a separate review before another migration.

Keep the account ID and compute UID mapping from the verified backup. Copies retain ordinary mode bits and modification times. Originals retain their ACLs and extended attributes. Sparse file copies may consume their full logical size. If a retry reports a staging conflict, inspect the staged data and receipt before choosing a recovery action.

## MPI runtime

Fresh installs and signed upgrades check the local runtime. APT hosts offering Open MPI 4 install missing `openmpi-bin` without replacing an existing version. Only build hosts need `libopenmpi-dev`. Elsewhere provide Open MPI 4 and ORTE or a site adapter. Hosts without a passing probe remain available to ordinary jobs.

`--skip-dependencies` applies to the invoking host only. To manage MPI separately, create `/etc/xirang/skip-mpi-packages` on each applicable node. Optional MPICH needs a compatible PMIx and UCX build installed separately.

Same-version corrections require an exact predecessor named in the signed package. The controller requires the target Agent commit and ignores heartbeats from the previous build for acceptance.
