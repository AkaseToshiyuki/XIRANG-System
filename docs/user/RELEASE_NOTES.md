# XIRANG 1.7.0 release notes

[By role](FIELD_GUIDE.md) · [First install and upgrades](LIFECYCLE.md) · [Software, arrays and MPI](PARALLEL.md)

Administrators can register executables in Build by version and architecture. Jobs pin verified, signed snapshots. Native compilation remains available in advanced builds. Users can submit single-node, batch and MPI jobs from forms, templates and previous jobs. Manifests support concurrency limits and retryable submission receipts.

Both local and distributed MPI jobs use reservations and a readiness barrier. The installer supports Open MPI 4 and existing site adapters. See [jobs and MPI](USAGE.md).

If the configured GPUs cannot be resolved, interactive terminals offer CPU resources only. Those terminals keep an empty device set. Start a new terminal to use GPUs after the original devices are detected again.

### Upgrade notes

A rolling install switches the controller service briefly. Check prerequisites and existing connections first. An empty worker receipt can no longer replace launcher output when members finish out of order. Inspect individual errors and exit status in job details.
