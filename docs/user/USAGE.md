# Using XIRANG

[English](USAGE.md) | [简体中文](USAGE.zh-CN.md)

[By role](FIELD_GUIDE.md) · [First install and upgrades](LIFECYCLE.md) · [Software, arrays and MPI](PARALLEL.md)

Applies to XIRANG **1.7.0**.

## Sign-in and alert handling

Account login is the default. Creating an API token leaves the current account
session unchanged. Save the secret when it is shown; it is invalid after one
successful authentication. Token sign-in exchanges it for a bounded
session that is also revoked when its source token is revoked. The API token list shows used, expired and revoked credentials separately. After an upgrade, a legacy token session whose source cannot be verified requires a new sign-in.

Preemption queues default to administrators. Administrators can grant selected user groups access and set their maximum preemption priority in Queue policies. The scheduler checks this permission again before interrupting a job.

In the alert center, **Ignore** applies to all current alerts of the same problem
type on the selected node, including new sources while that problem remains ignored.
The records and current readings remain in **Ignored**. Changes in readings or
severity do not reactivate them. Other nodes and other problem types remain active;
the node lamp is recalculated accordingly. Node-less alerts are ignored individually.
Ignore does not declare a repair. Sustained recovery closes the incident; a later
recurrence starts a new incident once no ignored member of that type remains.

## Quick start

1. Open `https://CONTROLLER_IP:8899` and enter the credential from the controller data directory’s `setup.token` to create the first administrator.
2. Create or review user groups, quotas, maximum runtime, and the default group.
3. Enroll Agents from **Node access**, then assign management, compute, or storage
   roles under **Node status**. Roles may overlap. Assign at most one primary and
   one backup manager. Only the active controller serves the panel on `8899`;
   the backup displays “Control panel installed”. See [Operations](OPERATIONS.md).
4. Confirm the default shared space, its target nodes, filesystem capacity, and
   permissions under **Shared storage**.
5. Load an administrator-published template or write a `XIRANG 1` script, validate
   it, and submit it under **Job scheduling**.
6. Follow queue reasons, current logs, alerts, per-node resources, and personal
   accounting from the corresponding workspaces.

The refresh interval, language, and light/dark theme are global controls in the
upper-right corner. The 2–60 second interval controls both browser refresh and the
negotiated Agent telemetry cadence; topology and alert pages show the latest state,
not a user-facing replay history.

## First sign-in

Open `https://CONTROLLER_IP:8899`. The first visit creates the administrator
account. Later user registrations require administrator approval. Regular users
can inspect node status and manage only their own jobs.

In Identity management, an administrator can choose a default user group for
future registrations or leave it unset. Changing the setting never rewrites
existing memberships. XIRANG accounts are control-plane identities and do not
create Linux users on cluster nodes.

## Keyboard and language controls

Use Tab and Shift+Tab to move between controls. The first link after sign-in
skips navigation and focuses the main content. In the topology graph, Enter or
Space selects the focused node or link. The folder picker keeps focus inside the
modal; Escape, Cancel or the close button returns to its opener. Entering a
subfolder focuses Parent, and returning to the root focuses the storage selector.
Changing language preserves the current page, form draft and terminal connection.

## Cluster settings

Administrators can edit the cluster display name and logo in the separate **Cluster
settings** page. Names contain 1–64 characters. Upload a PNG/JPEG up to 512 KiB and
2048 × 2048 pixels, preview it, save, or restore the defaults. The current sidebar,
sign-in page and browser title update after saving; other open pages update on
focus or within one minute. This presentation data is visible before sign-in. It
does not rename node identities, certificates or protocol identifiers.

Settings are saved and backed up with the controller database and synchronized
through external PostgreSQL state. Stale concurrent updates are rejected; reload
before editing again. Local password users can manage their email under **My profile**. Branding, alert policy and notification administration require an administrator.

## Log retention

Administrators can open **Cluster settings → Log retention** to see how much space job output, build output and collected node health events occupy together. Enter a whole number of GiB (at least 1), or 0 for no total size limit. The default is 0. Each job stream still retains its output tail, and node health events retain their per-node count and age limits. When total usage exceeds the configured cap, XIRANG removes the oldest log data first, which can shorten those windows. Setting a cap below current usage permanently deletes older data after confirmation. The size setting applies to these logs; host system journals, current node status, billing and operation audit records retain their existing policies.

## Email notifications and password recovery

In **Cluster settings → Email notifications**, configure an SMTP relay and sender, then choose a notification category or create a rule. Each rule has an editable subject, message and recipient groups. Highlighted fields such as `{node}` and `{sensor}` are filled in when an event occurs. The nine triggers cover hardware errors, sustained high temperatures, offline nodes, low storage, scheduling failures, a daily digest, account activation, monthly usage statements and administrator announcements. The temperature preset requires the same sensor to remain above 90 °C for longer than 15 minutes. Welcome messages and statements go to the account owner. Select groups to narrow their audience, to route operational alerts, or to target an announcement.

Administrators can view each address and its verification status in **Identity management → XIRANG accounts**. Choose **Edit email** to change or clear an address. Each replacement requires verification by its owner. Retired accounts are read-only.

Open **My profile → Account details** to edit the display name. Saving an empty name restores the username. Under **Hourly bill**, select a UTC date to see CPU, memory, GPU and storage charges. Batch usage is attributed to the hour of its observation. Interactive samples that cross hours are prorated. Batch charges recorded only as daily totals before the upgrade appear under **Daily-only history**.

Local users may supply an email at registration or change it under **My profile → Account details** after signing in with their password. Use **Verify email** with the code from the mailbox. To recover access, choose **Forgot password** on the sign-in screen, enter the username and verified address, then use the emailed code to set a new password. The code expires after 20 minutes. Existing sessions and tokens are revoked after reset.

## Alert and notification policy

Administrators can save trigger/recovery durations, notification filters, a
silence end time, and a delivery objective in **Cluster settings**. Durations
apply to interface alerts; job and storage protection remains immediate. Saved
policy survives restart and takes effect on subsequent evaluations/deliveries.
If another administrator changed it, reload before saving again.

Routing uses the webhook configured by the host administrator. Enabling the
route does not create a destination. Silence (up to 30 days), disabled routing,
severity and type filters affect notifications only. Suppressed records retain
their reason, cannot be manually retried and are not replayed when silence ends.
Clear the silence end time to resume notifications for new transitions.

The alert center reports delivery objectives over its latest **up to 200**
records, from event creation through successful HTTP completion. It separately
shows excluded suppressed, not-yet-due and older unmeasured records. This bounded
view is not a complete long-term SLO. A successful HTTP response does not prove
that a person received or read the message. Use arrow keys, Home and End to
switch alert tabs; alert title buttons open details using the keyboard.

## Overview heatmaps

The bottom of Cluster overview shows load and temperature for each node. CPU and RAM show utilization, and GPU cells show the highest available reading across devices on that node. A dash means a reading is unavailable. Offline nodes and samples older than three minutes are labeled.

## Node hardware

Administrators can select individual nodes or **Select all nodes** under **Cluster settings → Maintenance → Node hardware**.
Choose **Restart** or **Shut down**, review the node names and IDs, and confirm. Jobs and
terminal sessions on these hosts will be interrupted. The request receipt shows each
Agent’s response alongside the separately refreshed node status.

A **Scheduled by systemd** receipt confirms the host scheduled the action. A missing
receipt becomes **Outcome unknown** after 45 seconds. If the selection includes the
active controller, its action waits for the other nodes to acknowledge scheduling.
Reconnects never trigger another power request.

## System health and BMC

Administrators can select a node in **System health** to inspect source status,
BMC sensors, system errors, hardware-corrected events, recovery observations and
operator maintenance records. The Agent collects independently every 60 seconds.
Older Agents without negotiated `host-health-v1` do not report this data. Missing,
failed, stale and partial observations are explicit.

- Linux journal collection starts within the last 24 hours. It reads priority 0–4
  messages and correction/recovery events incrementally. Missing cursors, access
  failures and skipped records appear in collection status or coverage counters.
  Reading requires `journalctl` and access to the system journal.
- A local IPMI interface and `ipmitool` enable automatic BMC monitoring.
  Nodes without an exposed interface or a configured BMC can operate normally.
  When an interface or configured BMC is expected, a missing tool, access error
  or failed query appears as a collection problem.
- The Agent reads available SEL history in batches. **System health** reports
  backfill progress and flags full or overflowed hardware logs. Original BMC
  timing information is retained where available. The Agent leaves the hardware log
  intact and the controller orders these observations by receipt time.
- Each node retains up to 2,000 events for 30 days from first receipt. Source records
  are deduplicated. Older events, bursts and long outages can leave gaps. Automatic
  classification is a clue; inspect the original message.
- Neither a hardware correction nor a recovery observation proves root-cause
  repair. Administrators can append maintenance records with actor/time and an
  optional link to an original event. Original events remain intact.

Remote BMC access requires a numeric `XIRANG_BMC_HOST` address, `XIRANG_BMC_USERNAME`,
an absolute `XIRANG_BMC_PASSWORD_FILE`, and an explicit tool path in the Agent
environment. The password file must be a regular file owned by the Agent user
with mode 0600. Connections use IPMI v2 `lanplus` and cipher suite 17; the password
does not enter the Web console or command-line arguments. See the
[Agent environment example](../../deploy/config/xirang-agent.env.example).
Existing Redfish support remains a CPU-temperature fallback from a configured
HTTPS Thermal endpoint, rather than full Redfish management.

Locator control requires host opt-in with `XIRANG_BMC_ALLOW_IDENTIFY=true`. Console
administrators may request a 120-second light or turn it off. Commands have expiry,
replay records and auditing; the UI distinguishes queued, acknowledged, failed and
unknown outcomes. BMC acknowledgement does not replace physical LED verification.
The locator is the only writable BMC action in this view.

The Agent continues collection while its controller connection is unavailable.
Selected events are stored locally and, with negotiated `host-event-outbox-v1`,
removed only after the controller confirms its durable commit. Retries are
idempotent and do not replace current sensor snapshots. The queue is bounded by
4,096 events, 16 MiB of encoded event content and seven days since capture,
whichever is reached first; database overhead adds disk use. `event-outbox` reports
cumulative unacknowledged evictions and coverage warnings for journal and SEL.
These totals survive a restart. The current source status shows whether collection
is healthy now.
Controller retention remains 2,000 events per node and 30 days. A running Agent
is required; this is not lossless archival or independent backup. Older controllers
receive legacy snapshots while the pending queue stays bounded and delivery is
marked partial. See [operations](OPERATIONS.md#host-event-queue) for recovery.

## Enroll a node

An administrator can enroll a waiting Agent from the Nodes page:

1. Enter the node IP address.
2. Scan that IP for the Agent.
3. Check the reported hostname, architecture, and identity fingerprint.
4. Enter the one-time pairing code printed by the Agent installer (or shown in
   the `xirang-agent` service log), then approve enrollment.
5. Assign management, compute, and storage roles as needed. Roles can overlap.

A node can also join directly during installation with the controller IP and a
cluster join token.

## Network path selection

XIRANG uses fresh reciprocal probes to select inter-node paths: usable healthy
links first, higher negotiated capacity next, then lower measured latency.
Interface, address and route changes trigger new probes; periodic probes also
refresh latency. The Agent attempts three echoes per address pair and requires at least two replies. It reports their median RTT, averaging the two replies when exactly two succeed. A probe window retains unvisited paths with their original timestamps for up to 95 seconds. A measured failure or endpoint invalidation withdraws the affected evidence. Interface line rates are capacity bounds, not throughput tests.

Agent control, controller HTTP transfers and SSH file operations select transport
addresses without changing the enrolled TLS authority or SSH host identity. The
controller's mTLS listener must be reachable on the candidate addresses; new
interactive installations listen on all interfaces. Shared NFS mounts use the same
ranking after both ends support shared path selection. Busy tasks, builds or
terminals defer remounting; failed changes preserve or attempt to restore the
previous source. No forced or lazy unmount is used. Older Agents retain their
confirmed mount during a rolling upgrade.

New MPI allocations use the selected interfaces. Existing application sockets and
active file transfers finish on their established connections; XIRANG does not
rewrite host routes or promise transparent migration of running MPI applications.
Administrators can inspect directed candidates with GET /api/v1/network-paths
and the selected shared-mount endpoints in node results.

## Configure shared storage

On the Storage page, choose a source path on a storage node and the common mount
path used by compute nodes. Assign it to all nodes, one node group, or an explicit
set of nodes. An all-node or group assignment is reconciled when membership changes.
Verify permissions and the displayed directory usage and source-filesystem capacity
before scheduling jobs that use the path.

The managed `Build` share sits beside the primary personal share on its storage
node and follows the same node selection. All compute users can read software
at `~/Build`; cluster administrators can install and update it. An existing
managed Build tree retains its files when the dedicated share is created.

Shared-space export, mount and capacity-limit changes use the Agent mTLS channel.
New systemd installations enable `-shared-mount-control`; existing installations
must add it explicitly, preserving other flags. Both endpoints need upgraded
Agents, a running systemd host, root-owned programs and parent directories, and
NFS client tools. A source also needs a running kernel NFS server and the
`exportfs` and `rpc.nfsd` tools. Use `xirang-agent mount-check --export` on
storage sources and `xirang-agent mount-check` on clients before restarting a
drained node. Set `XIRANG_NFS_CLIENT_ONLY=1` for a client-only bundle installation.
The source still needs a management address for NFS. A node
without the capability fails explicitly; mutations never fall back to SSH. OpenRC
hosts do not support this capability yet.

File browsing, transfers and capacity reads still require the configured SSH user
and controller key. Limit its sudo rule to `mount-helper stats`, `file-list`,
`file-read`, `file-write`, `file-mkdir`, `file-rename` and `file-delete`; prepopulate
verified host keys. Existing broad helper rules must be migrated separately.
This SSH account remains a trusted administrator. Web ownership checks isolate API
users, but do not establish per-user authentication for direct all-squash NFS or
privileged SSH access.

Administrators can set a shared folder's capacity limit in GiB. The default is
zero (unlimited). A positive limit cannot exceed the disk's currently available
space or fall below the directory's allocated space; the host checks both when
applying it. Limits use ext4 or XFS project quotas and cover ordinary task writes,
NFS writes and Web uploads. The page distinguishes configured values from kernel
enforcement. Unsupported filesystems reject finite limits; XIRANG does not alter
filesystem-wide features or mount options automatically. All participating Agents
must be upgraded before relying on managed-workload quota protection. Trusted host
administrators and processes outside XIRANG retain their host privileges.

For a file-backed ext4 volume, available capacity is also bounded by the backing
disk's free space. Managed exports with the `mountpoint` option require the source
mount before exports or file operations can proceed. Creating or migrating such a
volume is a separate administrator operation; the capacity control does not do it.

Node enrollment establishes certificate-based Agent access; it does not install
an SSH key or create a general sudo account. Only a storage source using the file
helper needs the separately configured restricted SSH access described above.
The configured source address remains a bootstrap and identity reference. Fresh
path selection determines operational endpoints as described above.

A command acceptance is not completion. A lost result or timeout reports an unknown
outcome; inspect node results and the audit log before retrying. Existing mounts
must match the requested NFS source. Unmount refuses missing or ambiguous XIRANG
fstab ownership. Interrupted operations can leave partial effects; no automatic
rollback removes data or unrelated mounts.

## Submit a job

Jobs use a readable `XIRANG 1` text file:

```text
XIRANG 1

project = demo
queue = default
priority = 10
attempts = 1
artifact = https://controller.example:8899/artifacts/amd64/worker
sha256 = REPLACE_WITH_64_HEX_DIGEST
architecture = amd64
entrypoint = worker

cpu = 2
memory = 2G
timeout = 30m

arg = --input
arg = /shared/demo/input.dat
```

The artifact is downloaded and checked against `sha256`. Resource requests help
XIRANG select a compatible node and limit the workload. `cpu` is a positive
integer number of logical CPU cores. Memory uses `M`, `G`, or `T` (for example
`512M` or `4G`). Jobs cannot declare storage: administrators set user-group
storage quotas, and zero means unlimited. Never place passwords or access
tokens in a job file.

`timeout` accepts durations such as `12h`, `7d`, or `30d`. If it is omitted,
the job inherits the maximum runtime configured for the user's group. New and
legacy groups default to seven days; administrators can raise that limit, while
administrator accounts themselves are unlimited. A submission above its group
limit is rejected before it enters the queue. XIRANG also rejects a request
when its per-node CPU, memory, architecture, or device requirement exceeds
every enrolled compute node; temporary resource pressure still waits in queue.

An array creates up to 1,000 independent jobs and exposes
`XIRANG_ARRAY_INDEX`, `XIRANG_ARRAY_SIZE`, and `XIRANG_ARRAY_ID` to each task:

```text
array = 0-31
```

For file-driven parameter sweeps, keep one work item per non-empty line in a
shared-space manifest. XIRANG creates one observable child job per line and
apportions the children across up to `batch_nodes` compatible nodes using their
measured `ComputeWeight` (largest-remainder allocation):

```text
batch_space = share_default
batch_file = inputs/gromacs-tpr.txt
batch_arg = -s
batch_nodes = 4
batch_concurrency = 8
```

`batch_concurrency` optionally limits concurrent children of an array or manifest to 1–1000.
Weights set initial preferences. Busy nodes can be replaced within the candidate set.
Each manifest item gets its own working directory. Send an optional `requestId` (up to 128 bytes)
to `POST /api/v1/jobs/script` to recover the original jobs after a lost response.
Keys are scoped to the account. A different script needs a new key.

Each manifest line is appended to the base arguments, after `batch_arg` when it
is present. The manifest is limited to 1 MiB and 1,000 items. Batch manifests
and `array` are mutually exclusive. Shell loops still work inside a program,
but XIRANG can distribute and account for work only when it is expressed as an
array or manifest children.

Dependencies can be repeated. `afterok` is the default; `afterany` waits for
any terminal result:

```text
depends = job_abc123
depends = job_cleanup:afterany
```

If actual workspace use exceeds the administrator quota, or a compute node
falls below its filesystem safety reserve, XIRANG sends a critical alert and
suspends the process without releasing its CPU, memory, or device reservation.
The status includes the exact cause. The Agent resumes it when the condition
recovers; administrators can still cancel it.

Open or paste the file on the Jobs page, validate it, and add it to the queue.
The same file can be submitted with:

```bash
xirangctl \
  -server=https://CONTROLLER_IP:8899 \
  -ca-file=/path/to/ca.crt \
  -token-file=~/.config/xirang/token \
  submit-file job.xirang
```

Administrator-published Job templates are editable starting points; loading one
does not submit it automatically.

### Job templates

The CPU pi template uses a versioned program on the shared path. Check the mount, architecture and available resources before adjusting processes and iterations.

Administrators manage templates from **Jobs → Template management**. A template is
a complete `XIRANG 1` script and must pass the same server parser as a direct
submission. Names are unique, revisions prevent lost updates, and templates must
not contain credentials. Users select **Load and edit**, review every field, and
submit through the ordinary validation path; selecting a template never starts a
job automatically.

### Software library

Choose a version in **Software library** and select **New job**. The job stores
its exact selector, approved node IDs, SHA-256 digest, signature and runtime
requirements. A script can use the `selector` from `GET /api/v1/software` as
its `application` value. A bare application name retains automatic selection
of the most recently mapped variant for each node.

An administrator with a compute account can choose **Register from Build**.
Select a Linux 64-bit ELF executable up to 1 GiB, enter the version and target
architecture, and approve ready compute nodes with the Build volume mounted.
Provide the expected SHA-256 digest when available. The corresponding
`POST /api/v1/software` request uses a path relative to Build.

```json
{
  "application": "solver",
  "version": "1.0",
  "path": "solver/bin/solve",
  "architecture": "amd64",
  "runtimeNodeIds": ["node-a", "node-b"],
  "runtimeRequirements": {"libc.version": ">=2.31"}
}
```

Registration copies one executable to a unique path below
`Build/.xirang-software-v1`, verifies the stored checksum and signs the digest.
Install its dynamic libraries and any MPI runtime on each target. Agents must
trust the signing key to verify signatures. Keep shared snapshots available
for queued jobs, including after unpublishing a version. Submitting
`{"nodeIds":[]}` to `PUT /api/v1/builds/{id}/runtime-targets` unpublishes it.
Build history cleanup preserves published versions and leaves shared snapshots
in place. **Advanced builds** retains source builds, private outputs and SPDX
manifests.

### GROMACS example

GROMACS uses the ordinary build and script paths. In **Advanced builds**, create
separate `gromacs` variants such as `amd64-nvidia`, `amd64-amd`, `arm64-nvidia`,
and `amd64-cpu`. Select their runtime nodes and a shared output path. A recipe
may contain ordered direct-argv steps, for example CMake configuration followed
by `cmake --build`; XIRANG does not insert a shell. Then edit
[`examples/gromacs-md.xirang`](../../examples/gromacs-md.xirang):

```text
application = gromacs
cpu = 8
memory = 16G
env.OMP_NUM_THREADS = 8
arg = mdrun
arg = -s
arg = /shared/gromacs/project/topol.tpr
arg = -deffnm
arg = /shared/gromacs/project/run
```

At submission, XIRANG snapshots the signed variant mapped to each eligible node;
dispatch then uses that node's exact executable. An administrator may remap a
completed variant, which affects new submissions without mutating queued jobs.
All application outputs and SBOMs remain in the selected shared output directory.
For a sweep, use [`examples/gromacs-batch.xirang`](../../examples/gromacs-batch.xirang)
and a manifest containing one `.tpr` path per line.

### Multi-node and MPI allocations

Add three optional fields to request a gang allocation:

```text
nodes = 2
tasks_per_node = 2
launcher = native
```

For GPU jobs and compute terminals, placement uses PCI locality and the node's
effective CPU mask. When enough resources are free, the selected GPUs and
distinct physical cores share one NUMA domain. Under contention the scheduler
can use additional domains. An explicit CPU or NUMA mask constrains placement.
On the Nodes page, hover over an accelerator model to see its reported PCI
address, NUMA node and local logical CPUs.

Resources are per node. XIRANG reserves every node before starting any rank and
cancels the whole allocation if one member cannot prepare. `native` launches the
same verified artifact for every rank. `openmpi`, `mpich`, and `intelmpi` are
accepted only when every selected Agent reports a matching, self-tested XIRANG
runtime adapter. Installing `mpirun` alone does not advertise this capability.

The task receives `XIRANG_RANK`, `XIRANG_LOCAL_RANK`, `XIRANG_WORLD_SIZE`,
`XIRANG_HOSTFILE`, `XIRANG_NETWORK_INTERFACE`, and
`XIRANG_PRIMARY_ADDRESS`. Rank distribution uses the authenticated Agent
control channel; no cluster-wide SSH private-key distribution is required.

See [`examples/multinode-native.xirang`](../../examples/multinode-native.xirang) for
a complete editable script.

### Multi-architecture native builds

In **Builds**, use **File manager** to upload or organize source files. Use the folder picker in the recipe to select a source or output directory. Members can read the shared **Build** volume and publish to their own writable directory. Administrators can also publish to **Build**. Worker selectors and build history show the node display name when one is set.

When the controller reads sources through a storage node, each source snapshot can contain up to 1 GiB of archive data and 32,768 entries. On legacy volumes, member builds use the same authenticated file channel and ownership records as the file manager. Only files and directories visible to the member are included. An administrator can use a verified local legacy mount directly.

Build workers are ordinary enrolled Agents and are disabled unless an
administrator enables `-build-enabled` with a dedicated `xirang-build` user
and delegated cgroup v2 root. Native execution also requires enabled Landlock ABI 3 or newer (Linux 6.2+); it fails closed when unavailable. Toolchains and their dependencies must be installed in standard system paths (`/usr`, `/bin`, `/sbin`, `/lib`, `/lib64`). Build commands may read those paths, `/etc`, `/proc` and CPU information; they may write only their own workspace and basic null/random devices. Temporary files stay inside the workspace. Shared staging remains inaccessible even when NFS uses `all_squash`. See the [kernel Landlock documentation](https://docs.kernel.org/userspace-api/landlock.html). The controller chooses an online worker by the
recipe's exact architecture and toolchain; architecture is never emulated.

Native builds sharing a host UID run one at a time, including staging, artifact collection and workspace cleanup, across both Controller and Agent processes. Rerun the installer when upgrading to provision `/var/lib/xirang-build/locks` and the service write permissions. Cleanup failures or daemon crashes quarantine that UID persistently. Before clearing its `<uid>.lock` file, an administrator must stop both services, terminate all processes under that build UID and remove its residual private workspaces; then restart the services. Custom build UIDs require a root-owned, `xirang`-group lock file with mode `0660` in the same directory. Never give a build identity write access to the lock directory or its files.

The default roots live under
`/srv/xirang/XirangShare/.xirang/builds`. The controller computes and records a
deterministic SHA-256 for the selected source tree, then copies the pinned tree
into the shared work area. The selected Agent
copies it again into `/var/lib/xirang-build`, verifies the source SHA-256,
builds as the unprivileged build identity, and atomically publishes only the
declared output. The controller compares the Agent's output SHA-256 before it
signs the artifact and writes the SPDX SBOM. NFS may remain `all_squash`; do
not enable `no_root_squash` for this feature.

The Builds page shows the toolchain version, executable and supported target
architecture matrix reported by every ready worker. Cross-compilation is
eligible only when that matrix explicitly advertises the selected target.
Application builds also declare a variant, runtime entrypoint and runtime-node
mapping. Multiple hardware-specific variants may share one application name;
the scheduler resolves the correct signed output for the selected node.
Only administrators may publish global application mappings or change their
runtime nodes. Ordinary builders can still create private builds without an
application name. After upgrading from a version without routing approvals,
an administrator must review each existing application build and save its node
mapping again; unapproved legacy mappings are excluded from new job resolution.
Administrators can cancel active builds, delete completed records, and set a
record-count and age retention policy; cleanup removes build-manager artifacts
but not outputs deliberately published into a user shared space.
Enabling **Preserve successful builds permanently** excludes successful records,
signed artifact metadata, SBOM references, and application node routing from
automatic age/count cleanup. Failed and canceled records remain bounded by the
normal policy. An explicit administrator delete remains available.

When a user belongs to multiple groups, XIRANG applies the most restrictive
non-zero CPU, memory, accelerator, storage, concurrency and runtime limit.
Zero remains unlimited and cannot weaken a finite limit from another group.
Disabling any assigned group blocks new submissions. Administrators can also
choose to suspend queued jobs and terminate member login/terminal sessions as
part of the disable operation.

Use `launcher = openmpi` with Open MPI 4 and ORTE on every participating host.
Register a compatible MPI executable and substitute its selector in this two-host example with two ranks per host and two threads per rank.

```text
application = solver
cpu = 4
memory = 2G
nodes = 2
tasks_per_node = 2
launcher = openmpi
env.OMP_NUM_THREADS = 2
```

Local ranks split the assigned CPU and GPU masks and may share resources if oversubscribed.
Hosts need reciprocal verified IPv4 paths and temporary TCP connectivity.
Mutual TLS with per-attempt credentials protects bootstrap arguments. The MPI runtime handles application traffic. Submit the application directly without nesting mpirun.
The managed MPICH path requires a PMIx and CH4/UCX build. Some combinations log PMIx fence warnings. Check collective results for your application.
Absolute site backends set in the Agent's `XIRANG_MPI_OPENMPI_BACKEND` or
`XIRANG_MPI_MPICH_BACKEND` take precedence and must pass the `xirang-mpi-backend-v1` probe.
Jobs cannot override these settings.

## Usage accounting

Personal shared storage is metered across a user’s personal directories on each storage source. Every five minutes the controller records the observed size. The next successful sample closes the interval at the previous size; a missing owner or a gap longer than ten minutes starts a new baseline. Charges use GiB-days and the storage price in effect during the interval. Public Build files are excluded. The selected period and hourly bill show personal storage separately from job workspace storage. Historical periods preceding metering keep their original totals.

The Usage accounting workspace shows the signed-in user's measured CPU time,
sampled memory GiB-hours, allocated GPU device-hours, workspace activity, daily
heatmap, trend, and cost. Administrators can select any user and publish a new
effective-dated billing standard. Rate versions are immutable so later changes
do not rewrite an earlier period. The controller stores cumulative Agent
counters and daily aggregates in its transactional state database; it does not
derive invoices from user-declared resource values.

Batch workspace size is sampled on the first usage receipt, every 30 seconds, and at completion. An enforced group quota refreshes the size on every two-second receipt. Between measurements, accounting uses the last complete size.

Batch counter deltas accrue at the UTC observation time of each receipt. Version 1.6.3 retains separate counters when a rate changes within an hour. Older hourly records use the rate at the start of their hour. Older counters available only as a daily total keep the UTC closing rate and appear under **Daily-only history**.

The dashboard, hourly bill and monthly statement report each currency separately. API clients should read `costsByCurrency` for the original resource charges in millionths of each currency. Single-currency responses also populate the scalar cost and currency. A mixed response uses an empty scalar currency and zero scalar costs. If a period’s raw counters or monetary totals exceed their integer range, the API returns HTTP 422. Shorter date ranges remain queryable.

The same data is available to scripts and administrators:

```bash
xirangctl usage --from 2026-07-01 --to 2026-07-31
xirangctl usage-users --from 2026-07-01 --to 2026-07-31
xirangctl billing-rates
xirangctl billing-rate-create --currency CNY --cpu 0.25 --memory 0.02 --gpu 2.5
```

## View jobs

Regular users can view, follow, and cancel their own queued, running, and completed
jobs. Administrators can inspect cluster-wide queues, quota use, and scheduling
state.

Users with `queues.manage` can open **Job scheduling → Advanced settings** to edit queue policies, quotas, reservations and elasticity budgets. Existing `/queues` bookmarks open the new `/jobs/advanced` page.

## Manage nodes

Only administrators can change node roles, groups, compute priority, scheduling
constraints, certificates, or shared mounts.

Enabling the **management** role starts an Agent-owned HTTPS panel relay on port
`8899` of that node. The relay can reach only the controller recorded during
enrollment and uses the node's mTLS identity upstream. Removing the role stops
that relay. A node without the management role does not expose a Web service.
The original controller's `8899` listener remains owned by `xirangd`, so its
management role cannot be removed while that service is active.

## Connect to a node terminal

Users with `jobs.manage` permission (including user, operator and admin roles)
can open **Terminal access**. Select a node and enter that node's SSH username
and password in the login panel inside the terminal. Only the terminal is blocked
while signing in; navigation, the node selector and page settings remain available. XIRANG uses the controller as the SSH client;
the target SSH server determines the account's operating-system permissions.
XIRANG accounts are separate from node accounts and do not create SSH accounts.

Type directly in the terminal. Enter, Tab, arrow keys and Ctrl-C work as in an
SSH client; the terminal resizes with the page. Run installed command-line tools,
including `xirangctl`, with their normal authentication and task-submission options.
The terminal does not inject a controller API credential into the shell.

Switching nodes or leaving the page closes the current SSH connection. After a
disconnection, enter credentials again; after dismissing the dialog, click the
terminal or press Enter inside it to reopen login. Sessions expire after 10 minutes
idle or 30 minutes total. Disabling an account/group with session termination
also closes pending logins and connected shells. Passwords and terminal contents
are not saved in XIRANG audit records; connection metadata and byte counts are.
A disconnect does not cancel remote jobs intentionally detached from the shell.

The controller verifies the node's SSH host key with `--terminal-known-hosts`
(default: `<data-dir>/ssh/known_hosts`). An administrator must provision trusted
host keys for the registered management address; unknown or changed keys are
rejected before sending the password. Network paths are selected using the shared
path policy, with the management address retained as the SSH host identity.
Active connections are reassessed every 30 seconds; an observed path change
requires a new login because SSH shells cannot be migrated without interruption.

## Set the refresh interval

The top-right control accepts `2s` to `60s`. It controls both Web updates and the
negotiated Agent report interval. Shorter intervals increase control-plane and
network activity.

## Backups

Create and verify backups regularly, then keep copies on independent storage. See
the [operations guide](OPERATIONS.md) for recovery, upgrade, and rollback.

## Node display names

Administrators can choose **Display name** from a node’s action menu. The saved
name is used in node lists, topology, storage choices, builds and terminals; the
Agent hostname and node ID remain unchanged. Search accepts either name. Clear
the field to return to the hostname.

## Signed system templates and build availability

The controller signs versioned programs with a matching digest. Agents need the corresponding trusted build verification key. Administrator edits and deletions persist. Submit explicitly after loading a template.

**New build** requires a ready build worker. On an enrolled compute Agent, enable
`-build-enabled -build-cgroup-root=auto` and set `-build-workspace-root` to the
controller’s shared build workspace after that shared space is mounted. Use the
dedicated `xirang-build` account and installed toolchains; enabling a worker does
not launch a build. The build page reports when no worker is ready.

## Terminal files

Open **Files** after connecting to a compute terminal to browse the compute account’s home and mounted volumes. The Shared storage page uses the same controls. Right-click a directory and choose **Download folder** to save its contents as a ZIP, including empty directories. The archive skips symbolic links and special files.

- Click to select a file or folder. Double-click to open a folder or download a file. On a touchscreen, tap once to open. Use the path bar or the Back, Forward and Up buttons to navigate.
- Right-click an item or choose **⋯** to copy, cut, paste, rename or delete. Drag an item onto a folder to move it. Hold Ctrl or Alt while dragging to copy. **Upload** accepts files and folders from your computer. You can also drop them into the list.
- Large folders display entries as they arrive. Use the page arrows or filter by name across the folder. While a transfer is active, you can browse other folders or cancel the transfer.
- In the file list, use the arrow keys to select an item, Enter to open, Shift+F10 for its menu, F2 to rename and Delete to request deletion. Ctrl+C, Ctrl+X and Ctrl+V copy, cut and paste. Ctrl+F focuses the current folder filter. On macOS, use Command for the Ctrl shortcuts.

Compute accounts receive missing startup files during account synchronization, including `~/.profile` for login environment variables and `~/.bashrc` for interactive Bash settings. Add PATH entries to `~/.profile` and start a new login shell with `exec bash -l` to apply them.
