# XIRANG 1.7.0 field guide

[English](FIELD_GUIDE.md) | [简体中文](FIELD_GUIDE.zh-CN.md) · [Installation and upgrades](LIFECYCLE.md) · [Software and parallel jobs](PARALLEL.md)

On a new cluster, initialize the controller, approve one member and one compute node, then run a small job as that member. On an existing cluster start with the task you need.

| Goal | Where to start | What to verify |
|---|---|---|
| Give a colleague access | Identity management, registrations and groups | Sign-in works and the group has the intended limits |
| Provide storage | Shared storage, mount scope | A file in the personal directory opens in both terminal and Web |
| Publish an executable | Software library, Register from Build | A member sees the version and eligible nodes |
| Start interactive work | Terminals, compute terminal | Connection, cores, devices and expiry match the request |
| Run a sweep or a distributed job | Job scheduling, new job | Members, exit status, output and usage appear in job details |
| Reconcile cost | Profile, hourly bill and details | Time zone, date, currency and effective rate match the job |

## Accounts and resource limits

1. Verify the controller certificate over a trusted network and finish first-administrator setup. Use a regular account for daily work. Approve registration, review the default group, queues, concurrency, runtime and resource ceilings. Check inherited permissions before granting additional privileges.
2. Set a display name and email in the profile. Send the verification message and complete confirmation. Check the site mail settings first. For missing notifications, check verification, subscription, alert rules and delivery history in that order.
3. Roles govern administrative actions. Compute accounts map identities to hosts. Mount scope selects which nodes see a volume. Recheck all three after changing permissions. Members normally cannot browse another member’s personal directory.

## Volumes and files

- Keep the primary workspace and control growth with quotas. `Build` is a separate software area. Members read from its root and administrators maintain its contents. It needs no per-user subdirectories. When its quota is shared with the primary volume, count the remaining allowance once.
- Select the node with direct access to the filesystem as the source. Enter its source directory and a common absolute target path. Select all nodes, a group or specific nodes. Back up existing data and follow the [ownership migration procedure](OPERATIONS.md) before enabling personal directories. Review files of unknown ownership individually.
- Confirm export at the source and mounting at each target. The terminal home entry can lead directly to your own folder while the Web view shows a username under the volume root. Write a small file and read it from the other view. Check identity, node and submount before changing permissions. Keep the volume root protected.
- Select a directory in shared storage or the terminal file manager, use Upload for files or folders and the context menu to download a directory. Keep the connection open until completion. Verify size and contents before removing an original. Local home files do not automatically follow you between machines.

| Symptom | Check | Action |
|---|---|---|
| `source export is unavailable` | Source host, NFS server tools, export record | Restore the source before checking clients |
| `path_pending` | Source or path change, active work | Compare actual mounts, wait for a safe switch and preserve local contents |
| Visible but inaccessible | Identity binding, personal submount, authorized client address | Repair the failed mount and check both host and Agent views |
| No independent limit | Project quota support and enforcement on the source | Inspect the source filesystem before remounting |
| Usage unchanged | Sample time and last complete measurement | Wait for the next sample. Keep missing values distinct from zero |

## Interactive and queued work

Choose a host, CPU, memory, GPU count and duration. Start small. Check `id`, `pwd`, `ls -la` and visible devices. A disconnected allocation can still accrue charges. Use **End job**, wait for a terminal state and verify release. For unattended execution, replayable parameters or multiple nodes use the [parallel job guide](PARALLEL.md).

Administrators use the management terminal for host work. Keep system mount changes outside compute sessions. When fewer GPUs appear than configured, check driver enumeration and request only available devices. Open a new allocation for GPUs after recovery.

## On-call checks

1. Start with the overview, then inspect heartbeat age, sample times, allocations and individual health sources. Reachability, scheduling eligibility and event coverage are independent. Missing temperature is unknown.
2. Check observation time before shortening refresh intervals. Use adaptive refresh for large fleets. Faster polling cannot recover samples a host never sent.
3. For a Journal warning check local readability, pending events, oldest pending time and evictions. Match recent events over the same interval. Historical gaps can persist after current delivery resumes. Preserve cursors and queued records.
4. Check jobs, builds and interactive allocations before draining. Wait for terminal states after admission stops. Check for work launched outside the scheduler before shutdown, power control or unmounting.
5. Match allocation receipts to each time interval and then the user total. Distinguish CPU core-seconds, GiB-hours of memory, GPU-hours and storage integrated over time. Inspect personal volumes and workspaces. Reconcile currencies separately and check rate start dates. Confirm archive readability for historical queries.

[Interface reference](USAGE.md) · [Backup, recovery and availability](OPERATIONS.md) · [Release notes](RELEASE_NOTES.md)
