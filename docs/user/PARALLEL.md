# Running published programs and cross-host MPI jobs

[English](PARALLEL.md) | [简体中文](PARALLEL.zh-CN.md) · [Field guide](FIELD_GUIDE.md) · [Script reference](USAGE.md)

## Choose how to provide the program

- For an existing executable, an administrator places a versioned Linux 64-bit ELF in Build. Record its `sha256sum` at the source. Choose Register from Build, supply the relative path, name, version, architecture and requirements, and approve ready compute nodes with Build mounted. Check the dynamic loader and MPI ABI on each host.
- To compile source, choose an available builder, toolchain, target architecture, source and output in advanced builds. Configure a cross toolchain for a different target. Each line is a command and its arguments. Shell pipelines and redirection are not interpreted automatically. Review build output, publication digest and eligible nodes.
- Select the version in Software library and create a job. Substitute the published selector for `solver` below. With a bare name, compatible nodes can resolve different recent mappings. Keep the exact selection, digest and input list for reproducibility.

## Single jobs, arrays and file manifests

```text
application = solver
cpu = 2
memory = 1G
timeout = 10m
arg = input.dat
```

Pass one argument per `arg` line. The application must be able to find `input.dat`. Replace it with an accessible input. Preview the resources and nodes, verify runtime and working directory and protect previous outputs.

For four independent indices add `array = 0-3` and `batch_concurrency = 2` to a single-node job. To split work by input file, use the following script instead. Substitute the volume ID and relative manifest path. Use one input per line. If the program needs a flag before each input, add `batch_arg = -i` or its equivalent.

```text
application = solver
cpu = 2
memory = 1G
batch_space = YOUR_SPACE_ID
batch_file = YOUR_USERNAME/inputs.txt
batch_nodes = 2
batch_concurrency = 2
```

Choose either an array or a manifest. Manifest children run independently on single nodes. `batch_nodes` takes 1–128 and `batch_concurrency` takes 1–1000 subject to group, queue and capacity constraints. Give each child a distinct output. Check job history after a lost response. An API retry must preserve both the request ID and the exact script. Use a new ID when changing the script.

## Four ranks across two hosts

```text
application = solver
cpu = 4
memory = 2G
nodes = 2
tasks_per_node = 2
launcher = openmpi
env.OMP_NUM_THREADS = 2
timeout = 15m
```

The request reserves four cores and 2 GiB per host with two ranks on each, for eight cores, 4 GiB and four ranks overall. The application must support two OpenMP threads per process. Use `native` for independent workers that consume rank environment variables. Submit an MPI application directly without nesting `mpirun`. The allocation waits for all members to prepare. Check each exit code and both streams if a member fails.

1. Run `mpirun.openmpi --version` and check `/usr/bin/orted` on both hosts. The default adapter requires Open MPI 4 and ORTE. On apt systems with an eligible candidate and no existing runtime, the installer adds only `openmpi-bin`. It preserves existing runtimes. Opt out with `--skip-dependencies` or `/etc/xirang/skip-mpi-packages`. Install development headers on builders separately.
2. Check launcher capabilities, libraries, reciprocal IPv4 paths and temporary TCP connectivity. Managed MPICH also requires PMIx and CH4/UCX. Sites can set absolute Agent-side paths in `XIRANG_MPI_OPENMPI_BACKEND` or `XIRANG_MPI_MPICH_BACKEND`. Each backend must pass its capability probe.
3. Start with small inputs on one host and repeat on two. Check for ranks 0–3 and two processes per host. If each contributes `rank + 1` to a sum, every rank should get 10. Inspect each effective mask. A CPU time quota and the number of visible CPUs can differ, especially on non-SMT virtual hosts. Check actual connections and bytes transferred for cross-host traffic.
4. For a long queue, check eligible nodes for that version, launcher support, per-node resources, network, groups and cordons. For early exits, inspect loader errors, shared inputs, permissions and peer logs. After cancellation wait for every member’s final report and resource release before resubmission.
