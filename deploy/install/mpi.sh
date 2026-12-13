#!/bin/sh
# Only run from a verified native package, on the machine being installed.
set -eu
umask 022
export LC_ALL=C
if [ "${XIRANG_SKIP_DEPENDENCIES:-0}" = 1 ] || [ -n "${DESTDIR:-}" ] || [ -e /etc/xirang/skip-mpi-packages ]; then
    exit 0
fi
compatible() {
    [ -x /usr/bin/orted ] && /usr/bin/mpirun.openmpi --version 2>/dev/null | grep -Fq '(OpenRTE) 4.'
}
if compatible; then
    exit 0
fi
# Never swap MPI implementations or major versions to satisfy the probe.
if [ -x /usr/bin/mpirun.openmpi ] || ! command -v apt-get >/dev/null || ! command -v apt-cache >/dev/null; then
    echo 'Managed MPI unavailable. Provide Open MPI 4 with ORTE or configure a site adapter.' >&2
    exit 0
fi
version=$(apt-cache policy openmpi-bin | awk '/Candidate:/ {print $2; exit}')
case "${version#*:}" in
    4.*) ;;
    *) echo 'No Open MPI 4 candidate. Configure the package index or a site adapter.' >&2; exit 0 ;;
esac
# Keep a runtime-only worker small. Compiler headers are only needed to build applications.
export DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l
apt-get -y --no-install-recommends --no-remove --no-upgrade install openmpi-bin
compatible || { echo 'Open MPI 4 installation did not provide a working ORTE launcher.' >&2; exit 1; }
