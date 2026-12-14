#!/bin/sh
set -eu

PROGRAM=${0##*/}

# The verification file is provisioned independently on every host.
RELEASE_SIGNING_PUBLIC_KEY=
VERIFIER_SHA256='3a2f9789017e3672d9309efb8489710c77b6a17cdbb5610050c198787d9e23c2'
load_verifier() {
    verifier=/etc/xirang/release-signing.pub
    # The host config directory may be searchable only by root and the
    # service group. Use the same privilege boundary as the state checks.
    # For --destdir, run_root always runs as the invoking user.
    run_root test -f "$verifier" && ! run_root test -L "$verifier" ||
        fail "Provision the release verification file as described in docs/user/LIFECYCLE.md"
    size=$(run_root wc -c "$verifier" | awk '{print $1}')
    [ "${size:-4097}" -le 4096 ] || fail "Invalid verification file"
    digest=$(run_root sha256sum "$verifier") || fail "Cannot hash verification file"
    [ "${digest%% *}" = "$VERIFIER_SHA256" ] || fail "Release verification file fingerprint mismatch"
    RELEASE_SIGNING_PUBLIC_KEY=$(run_root cat "$verifier") || fail "Cannot load verification file"
    actual=$(printf '%s\n' "$RELEASE_SIGNING_PUBLIC_KEY" | sha256sum | awk '{print $1}')
    [ "$actual" = "$VERIFIER_SHA256" ] || fail "Release verification file fingerprint mismatch"
}

REPOSITORY=${XIRANG_GITHUB_REPOSITORY:-AkaseToshiyuki/XIRANG-System}
RELEASE_VERSION=${XIRANG_VERSION:-latest}
ARCHIVE_PATH=
EXPECTED_SHA256=
SKIP_DEPENDENCIES=0
ALLOW_UNSYNCHRONIZED_CLOCK=0
NONINTERACTIVE=0
UPGRADE=0
PREPARE_UPDATER=0
EXISTING=0
DESTDIR_VALUE=
TEMP_DIR=
CURL_CONFIG=
CA_STORE_RETRIED=0
PATH="${PATH}:/usr/sbin:/sbin"
export PATH

usage() {
    cat <<EOF
Install a verified XIRANG native Linux release.

Usage:
  ./${PROGRAM} [options]

Options:
  --version VERSION          Install a release tag/version (default: latest)
  --repo OWNER/REPO          GitHub repository (default: ${REPOSITORY})
  --archive PATH             Install a local release archive
  --sha256 HASH              Expected SHA-256 for a local archive. Supplying it
                             establishes trust out of band and replaces the
                             release signature check.
  --skip-dependencies        Do not invoke the host package manager
  --allow-unsynchronized-clock
                             Continue when NTP cannot synchronize (not recommended)
  --prepare-updater          Bootstrap the receiver once on a pre-1.6.4 worker
  --upgrade                  Consent to a rolling upgrade on an enrolled controller
  --non-interactive          Install files without the role setup wizard
  --destdir PATH             Stage files below PATH without root
  -h, --help                 Show this help

EOF
}

log() {
    printf '%s\n' "[XIRANG] $*"
}

fail() {
    printf '%s\n' "[XIRANG] ERROR: $*" >&2
    exit 1
}

cleanup() {
    if [ -n "${TEMP_DIR}" ] && [ -d "${TEMP_DIR}" ]; then
        rm -rf "${TEMP_DIR}"
    fi
}

trap cleanup EXIT
trap 'exit 130' HUP INT TERM

need_value() {
    [ "$#" -ge 2 ] || fail "$1 requires a value"
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        --version)
            need_value "$@"
            RELEASE_VERSION=$2
            shift 2
            ;;
        --repo)
            need_value "$@"
            REPOSITORY=$2
            shift 2
            ;;
        --archive)
            need_value "$@"
            ARCHIVE_PATH=$2
            shift 2
            ;;
        --sha256)
            need_value "$@"
            EXPECTED_SHA256=$2
            shift 2
            ;;
        --skip-dependencies)
            SKIP_DEPENDENCIES=1
            shift
            ;;
        --allow-unsynchronized-clock)
            ALLOW_UNSYNCHRONIZED_CLOCK=1
            shift
            ;;
        --prepare-updater)
            PREPARE_UPDATER=1
            shift
            ;;
        --upgrade)
            UPGRADE=1
            shift
            ;;
        --non-interactive)
            NONINTERACTIVE=1
            shift
            ;;
        --destdir)
            need_value "$@"
            DESTDIR_VALUE=$2
            NONINTERACTIVE=1
            shift 2
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            fail "unknown option: $1 (run ./${PROGRAM} --help)"
            ;;
    esac
done

case "${REPOSITORY}" in
    *[!A-Za-z0-9_.-]*/*|*/*[!A-Za-z0-9_.-]*|*/*/*|/*|*/|"")
        fail "--repo must use OWNER/REPO format"
        ;;
    */*) ;;
    *) fail "--repo must use OWNER/REPO format" ;;
esac
case "${RELEASE_VERSION}" in
    *[!A-Za-z0-9_.-]*|"")
        fail "--version contains unsupported characters"
        ;;
esac

[ "$(uname -s)" = "Linux" ] || fail "this installer supports Linux only"
case "$(uname -m)" in
    x86_64|amd64)
        ARCH=amd64
        ;;
    aarch64|arm64)
        ARCH=arm64
        ;;
    *)
        fail "unsupported CPU architecture: $(uname -m); use AMD64 or ARM64"
        ;;
esac

if [ -z "${DESTDIR_VALUE}" ]; then
    if [ "$(id -u)" -eq 0 ]; then
        SUDO=
    else
        command -v sudo >/dev/null 2>&1 ||
            fail "sudo is required; install sudo or run this installer as root"
        log "System installation needs administrator privileges."
        log "sudo will now request your password using its normal terminal prompt."
        sudo -v
        SUDO=sudo
    fi
else
    SUDO=
    case "${DESTDIR_VALUE}" in
        /*) ;;
        *) fail "--destdir must be an absolute path" ;;
    esac
fi
if [ ! -t 0 ]; then
    NONINTERACTIVE=1
fi

run_root() {
    if [ -n "${SUDO}" ]; then
        sudo "$@"
    else
        "$@"
    fi
}

legacy_ed25519() {
    # OpenSSL 1.1.1 exposes one-shot Ed25519 verification through libcrypto,
    # although its pkeyutl command does not expose the raw-message operation.
    python3 -I - "${RELEASE_SIGNING_PUBLIC_KEY}" "$@" <<'PY'
import ctypes as c
import sys

for soname in ("libcrypto.so.1.1", "libcrypto.so.3", "libcrypto.so"):
    try:
        lib = c.CDLL(soname)
        verify = lib.EVP_DigestVerify
        break
    except (OSError, AttributeError):
        continue
else:
    sys.exit(2)

pointer = c.c_void_p

def function(name, result, *arguments):
    entry = getattr(lib, name)
    entry.restype = result
    entry.argtypes = arguments
    return entry

bio_new = function("BIO_new_mem_buf", pointer, c.c_char_p, c.c_int)
bio_free = function("BIO_free", c.c_int, pointer)
key_read = function("PEM_read_bio_PUBKEY", pointer, pointer, pointer, pointer, pointer)
key_free = function("EVP_PKEY_free", None, pointer)
context_new = function("EVP_MD_CTX_new", pointer)
context_free = function("EVP_MD_CTX_free", None, pointer)
init = function("EVP_DigestVerifyInit", c.c_int, pointer, pointer, pointer, pointer, pointer)
verify.restype = c.c_int
verify.argtypes = (pointer, c.c_char_p, c.c_size_t, c.c_char_p, c.c_size_t)

public_key = sys.argv[1].encode("ascii")
bio = bio_new(public_key, len(public_key))
if not bio:
    sys.exit(2)
key = key_read(bio, None, None, None)
bio_free(bio)
if not key:
    sys.exit(2)
context = context_new()
try:
    if not context or init(context, None, None, None, key) != 1:
        sys.exit(2)
    if len(sys.argv) == 2:
        sys.exit(0)
    with open(sys.argv[2], "rb") as manifest, open(sys.argv[3], "rb") as signature:
        message = manifest.read(131073)
        signed = signature.read(65)
    if len(message) > 131072 or len(signed) != 64:
        sys.exit(1)
    sys.exit(0 if verify(context, signed, len(signed), message, len(message)) == 1 else 1)
finally:
    context_free(context)
    key_free(key)
PY
}

signature_backend() {
    if command -v openssl >/dev/null 2>&1 && openssl pkeyutl -help 2>&1 | grep -q -- '-rawin'; then
        printf '%s\n' openssl
    elif command -v python3 >/dev/null 2>&1 && legacy_ed25519 >/dev/null 2>&1; then
        printf '%s\n' libcrypto
    else
        return 1
    fi
}

has_https_ca_store() {
    for ca_file in "${CURL_CA_BUNDLE:-}" "${SSL_CERT_FILE:-}" /etc/ssl/certs/ca-certificates.crt \
        /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/cert.pem; do
        [ -n "${ca_file}" ] && [ -s "${ca_file}" ] && return 0
    done
    [ -n "${SSL_CERT_DIR:-}" ] && [ -d "${SSL_CERT_DIR}" ]
}

has_json_reader() {
    command -v jq >/dev/null 2>&1 || { command -v python3 >/dev/null 2>&1 && python3 -I -c 'import json' >/dev/null 2>&1; }
}

missing_runtime_commands() {
    set -- tar gzip sha256sum install
    if [ -z "${DESTDIR_VALUE}" ]; then
        set -- "$@" ping ssh sshd ssh-keygen sudo visudo mountpoint mount umount mount.nfs
        if ! command -v ip >/dev/null 2>&1 || ! ip -j route show >/dev/null 2>&1; then
            printf '%s\n' ip-json
        fi
        if command -v systemctl >/dev/null 2>&1; then
            set -- "$@" useradd groupadd usermod systemd-tmpfiles
        elif ! command -v useradd >/dev/null 2>&1 && ! command -v adduser >/dev/null 2>&1; then
            set -- "$@" useradd
        fi
        if [ "${XIRANG_NFS_CLIENT_ONLY:-0}" != "1" ]; then
            set -- "$@" exportfs rpc.nfsd
        fi
    fi
    if [ -z "${ARCHIVE_PATH}" ]; then
        set -- "$@" curl
        if ! has_json_reader; then
            set -- "$@" jq
        fi
        if ! command -v curl >/dev/null 2>&1 && ! has_https_ca_store; then
            printf '%s\n' ca-certificates
        fi
    fi
    if [ -z "${EXPECTED_SHA256}" ] && ! signature_backend >/dev/null; then
        printf '%s\n' ed25519-verifier
    fi
    for command_name do
        if ! command -v "${command_name}" >/dev/null 2>&1; then
            printf '%s\n' "${command_name}"
        fi
    done
}

package_for() {
    case "$1:$2" in
        emerge:ca-certificates) printf '%s\n' app-misc/ca-certificates ;;
        emerge:curl) printf '%s\n' net-misc/curl ;;
        emerge:jq) printf '%s\n' app-misc/jq ;;
        emerge:tar) printf '%s\n' app-arch/tar ;;
        emerge:gzip) printf '%s\n' app-arch/gzip ;;
        emerge:sha256sum|emerge:install) printf '%s\n' sys-apps/coreutils ;;
        emerge:ed25519-verifier) printf '%s\n' dev-libs/openssl ;;
        emerge:ip-json) printf '%s\n' sys-apps/iproute2 ;;
        emerge:ping) printf '%s\n' net-misc/iputils ;;
        emerge:mountpoint|emerge:mount|emerge:umount) printf '%s\n' sys-apps/util-linux ;;
        emerge:ssh|emerge:sshd|emerge:ssh-keygen) printf '%s\n' net-misc/openssh ;;
        emerge:sudo|emerge:visudo) printf '%s\n' app-admin/sudo ;;
        emerge:useradd|emerge:groupadd|emerge:usermod) printf '%s\n' sys-apps/shadow ;;
        emerge:systemd-tmpfiles) printf '%s\n' sys-apps/systemd ;;
        emerge:mount.nfs|emerge:exportfs|emerge:rpc.nfsd) printf '%s\n' net-fs/nfs-utils ;;
        *:ca-certificates|*:curl|*:jq|*:tar|*:gzip) printf '%s\n' "$2" ;;
        *:sha256sum|*:install) printf '%s\n' coreutils ;;
        *:ed25519-verifier) printf '%s\n' openssl ;;
        dnf:ip-json|yum:ip-json) printf '%s\n' iproute ;;
        *:ip-json) printf '%s\n' iproute2 ;;
        apt-get:ping) printf '%s\n' iputils-ping ;;
        *:ping) printf '%s\n' iputils ;;
        apt-get:mount|apt-get:umount) printf '%s\n' mount ;;
        *:mountpoint|*:mount|*:umount) printf '%s\n' util-linux ;;
        apt-get:ssh|apt-get:ssh-keygen) printf '%s\n' openssh-client ;;
        dnf:ssh|dnf:ssh-keygen|yum:ssh|yum:ssh-keygen) printf '%s\n' openssh-clients ;;
        apt-get:sshd|dnf:sshd|yum:sshd) printf '%s\n' openssh-server ;;
        *:ssh|*:sshd|*:ssh-keygen) printf '%s\n' openssh ;;
        *:sudo|*:visudo) printf '%s\n' sudo ;;
        apt-get:useradd|apt-get:groupadd|apt-get:usermod) printf '%s\n' passwd ;;
        dnf:useradd|dnf:groupadd|dnf:usermod|yum:useradd|yum:groupadd|yum:usermod) printf '%s\n' shadow-utils ;;
        *:useradd|*:groupadd|*:usermod) printf '%s\n' shadow ;;
        *:systemd-tmpfiles) printf '%s\n' systemd ;;
        apt-get:mount.nfs) printf '%s\n' nfs-common ;;
        apt-get:exportfs|apt-get:rpc.nfsd) printf '%s\n' nfs-kernel-server ;;
        zypper:mount.nfs) printf '%s\n' nfs-client ;;
        zypper:exportfs|zypper:rpc.nfsd) printf '%s\n' nfs-kernel-server ;;
        *:mount.nfs|*:exportfs|*:rpc.nfsd) printf '%s\n' nfs-utils ;;
        *) fail "no package mapping for $2 on $1" ;;
    esac
}

package_manager() {
    for candidate in apt-get dnf yum zypper pacman apk xbps-install emerge; do
        if command -v "${candidate}" >/dev/null 2>&1; then
            printf '%s\n' "${candidate}"
            return
        fi
    done
    return 1
}

install_packages() {
    package_manager_name=$1
    shift
    case "${package_manager_name}" in
        apt-get)
            run_root apt-get update &&
                run_root env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "$@"
            ;;
        dnf|yum) run_root "${package_manager_name}" install -y "$@" ;;
        zypper) run_root zypper --non-interactive install "$@" ;;
        pacman) run_root pacman -S --needed --noconfirm "$@" ;;
        apk) run_root apk add "$@" ;;
        xbps-install) run_root xbps-install -Sy "$@" ;;
        emerge) run_root emerge --noreplace "$@" ;;
    esac
}

install_dependencies() {
    missing=$(missing_runtime_commands)
    if [ -z "${missing}" ]; then
        log "Required host tools are already installed."
        return
    fi
    missing_summary=$(printf '%s' "${missing}" | tr '\n' ' ')
    if [ "${SKIP_DEPENDENCIES}" -eq 1 ] || [ -n "${DESTDIR_VALUE}" ]; then
        case " ${missing_summary} " in
            *" ed25519-verifier "*)
                log "Use openssl pkeyutl -rawin, or existing Python 3 with Ed25519-capable libcrypto. A trusted SHA-256 can be supplied with --sha256."
                ;;
        esac
        fail "missing required tools: ${missing_summary}"
    fi
    manager=$(package_manager) || fail "no supported package manager found. Install these tools: ${missing_summary}"
    set --
    for command_name in ${missing}; do
        package=$(package_for "${manager}" "${command_name}")
        case " $* " in
            *" ${package} "*) ;;
            *) set -- "$@" "${package}" ;;
        esac
    done
    log "Installing missing host tools: ${missing_summary}"
    install_packages "${manager}" "$@"
    missing=$(missing_runtime_commands)
    [ -z "${missing}" ] || fail "dependency installation did not provide: $(printf '%s' "${missing}" | tr '\n' ' ')"
}

if [ -z "${DESTDIR_VALUE}" ] &&
   ! command -v systemctl >/dev/null 2>&1 &&
   { ! command -v rc-service >/dev/null 2>&1 || ! command -v rc-update >/dev/null 2>&1; }; then
    fail "XIRANG service installation requires systemd or OpenRC"
fi

if [ "${PREPARE_UPDATER}" = 1 ] && { [ "${UPGRADE}" = 1 ] || [ -n "${DESTDIR_VALUE}" ] ||
    ! run_root test -s /var/lib/xirang-agent/state.json || run_root test -e /var/lib/xirang/admin.token; }; then
    fail "--prepare-updater is only for an enrolled worker"
fi
if [ -z "${DESTDIR_VALUE}" ] && { run_root test -e /var/lib/xirang-agent/state.json || run_root test -e /var/lib/xirang/admin.token; }; then
    EXISTING=1
elif [ "${UPGRADE}" = 1 ]; then
    fail "--upgrade requires an enrolled controller"
else
    install_dependencies
fi

time_sync_is_ready() {
    if command -v timedatectl >/dev/null 2>&1; then
        synchronized=$(LC_ALL=C timedatectl show -p NTPSynchronized --value 2>/dev/null || true)
        [ "${synchronized}" = "yes" ] && return 0
    fi
    if command -v chronyc >/dev/null 2>&1; then
        LC_ALL=C chronyc tracking 2>/dev/null | grep -Eq '^Leap status[[:space:]]*:[[:space:]]*Normal$' && return 0
    fi
    if command -v ntpq >/dev/null 2>&1; then
        LC_ALL=C ntpq -pn 2>/dev/null | grep -Eq '^\*' && return 0
    fi
    return 1
}

install_time_sync_package() {
    if [ "${SKIP_DEPENDENCIES}" -eq 1 ]; then
        return 1
    fi
    log "Installing Chrony for cluster clock synchronization."
    if command -v apt-get >/dev/null 2>&1; then
        run_root apt-get update
        run_root env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends chrony
    elif command -v dnf >/dev/null 2>&1; then
        run_root dnf install -y chrony
    elif command -v yum >/dev/null 2>&1; then
        run_root yum install -y chrony
    elif command -v zypper >/dev/null 2>&1; then
        run_root zypper --non-interactive install chrony
    elif command -v pacman >/dev/null 2>&1; then
        run_root pacman -S --needed --noconfirm chrony
    elif command -v apk >/dev/null 2>&1; then
        run_root apk add chrony
    elif command -v xbps-install >/dev/null 2>&1; then
        run_root xbps-install -Sy chrony
    elif command -v emerge >/dev/null 2>&1; then
        run_root emerge --noreplace net-misc/chrony
    else
        return 1
    fi
}

enable_time_sync() {
    if command -v systemctl >/dev/null 2>&1; then
        if command -v timedatectl >/dev/null 2>&1; then
            run_root timedatectl set-ntp true >/dev/null 2>&1 || true
        fi
        # Prefer Chrony when present; fall back to the systemd client otherwise.
        for service_name in chronyd chrony systemd-timesyncd; do
            if run_root systemctl cat "${service_name}.service" >/dev/null 2>&1; then
                run_root systemctl enable --now "${service_name}.service" >/dev/null
                break
            fi
        done
    elif command -v rc-update >/dev/null 2>&1; then
        for service_name in chronyd chrony; do
            if [ -x "/etc/init.d/${service_name}" ]; then
                run_root rc-update add "${service_name}" default >/dev/null 2>&1 || true
                run_root rc-service "${service_name}" start >/dev/null 2>&1 || true
                break
            fi
        done
    fi
}

wait_for_time_sync() {
    attempts=0
    while [ "${attempts}" -lt 20 ]; do
        time_sync_is_ready && return 0
        attempts=$((attempts + 1))
        sleep 1
    done
    return 1
}

ensure_time_sync() {
    [ -z "${DESTDIR_VALUE}" ] || return 0
    log "Checking cluster clock synchronization."
    enable_time_sync
    if [ "${ALLOW_UNSYNCHRONIZED_CLOCK}" -eq 1 ]; then
        if time_sync_is_ready; then
            log "System clock is synchronized."
        else
            log "WARNING: continuing without confirmed clock synchronization."
            log "mTLS, OIDC, telemetry ordering, and accounting may fail until time is synchronized."
        fi
        return 0
    fi
    if wait_for_time_sync; then
        log "System clock is synchronized."
        return 0
    fi
    if ! command -v chronyc >/dev/null 2>&1; then
        install_time_sync_package || true
        enable_time_sync
        if wait_for_time_sync; then
            log "System clock is synchronized with Chrony."
            return 0
        fi
    fi
    fail "clock synchronization was not confirmed; check NTP connectivity or rerun with --allow-unsynchronized-clock"
}

if [ "${EXISTING}" = 0 ]; then ensure_time_sync; fi

TEMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/xirang-install.XXXXXX")
umask 077

read_token() {
    github_token=${GITHUB_TOKEN:-${GH_TOKEN:-}}
    if [ -z "${github_token}" ]; then
        return
    fi
    case "${github_token}" in
        *[!A-Za-z0-9_.-]*)
            fail "GitHub token contains unsupported characters"
            ;;
    esac
    CURL_CONFIG="${TEMP_DIR}/curl-auth.conf"
    {
        printf 'header = "Authorization: Bearer %s"\n' "${github_token}"
        printf 'header = "X-GitHub-Api-Version: 2022-11-28"\n'
    } > "${CURL_CONFIG}"
    chmod 0600 "${CURL_CONFIG}"
    github_token=
    unset GITHUB_TOKEN GH_TOKEN
}

restore_https_ca_store() {
    [ "${CA_STORE_RETRIED}" -eq 0 ] && [ "${SKIP_DEPENDENCIES}" -eq 0 ] && [ -z "${DESTDIR_VALUE}" ] || return 1
    [ -z "${CURL_CA_BUNDLE:-}${SSL_CERT_FILE:-}${SSL_CERT_DIR:-}" ] || return 1
    if has_https_ca_store; then
        return 1
    fi
    ca_manager=$(package_manager) || return 1
    CA_STORE_RETRIED=1
    log "Installing the system CA certificates for HTTPS downloads."
    install_packages "${ca_manager}" "$(package_for "${ca_manager}" ca-certificates)"
}

curl_to_file() {
    output=$1
    accept=$2
    url=$3
    if [ -n "${CURL_CONFIG}" ]; then
        set -- --config "${CURL_CONFIG}"
    else
        set --
    fi
    download_retries=0
    while :; do
        if curl "$@" --fail --silent --show-error --location --retry 3 \
            --connect-timeout 15 --speed-limit 1 --speed-time 30 \
            -H "Accept: ${accept}" -o "${output}" -- "${url}"; then
            return 0
        else
            download_status=$?
        fi
        # curl's standard retry policy does not include early TLS and TCP EOF.
        case "${download_status}" in
            60|77)
                restore_https_ca_store || return "${download_status}"
                continue
                ;;
            35|56) ;;
            *) return "${download_status}" ;;
        esac
        [ "${download_retries}" -lt 2 ] || return "${download_status}"
        download_retries=$((download_retries + 1))
        sleep "${download_retries}"
    done
}

release_asset() {
    if command -v jq >/dev/null 2>&1; then
        jq -r --arg mode "$1" --arg name "$2" --arg field "$3" '
            [.assets[]? | select(if $mode == "suffix" then (.name | endswith($name)) else .name == $name end)][0][$field] // empty
        ' "${metadata}"
    else
        python3 -I - "${metadata}" "$@" <<'PY'
import json
import sys

path, mode, name, field = sys.argv[1:]
with open(path, encoding="utf-8") as response:
    release = json.load(response)
for asset in release.get("assets", []):
    asset_name = asset.get("name", "")
    if (asset_name.endswith(name) if mode == "suffix" else asset_name == name):
        value = asset.get(field)
        if isinstance(value, str):
            print(value)
        break
PY
    fi
}

archive_name=
checksum_file="${TEMP_DIR}/SHA256SUMS"
signature_file="${TEMP_DIR}/SHA256SUMS.sig"

verify_release_signature() {
    backend=$(signature_backend) ||
        fail "Ed25519 verification requires openssl pkeyutl -rawin or existing Python 3 with Ed25519-capable libcrypto. For a trusted local digest, pass --sha256."
    case "${backend}" in
        openssl)
            printf '%s\n' "${RELEASE_SIGNING_PUBLIC_KEY}" > "${TEMP_DIR}/release-signing.pub"
            openssl pkeyutl -verify -pubin -inkey "${TEMP_DIR}/release-signing.pub" \
                -rawin -in "${checksum_file}" -sigfile "${signature_file}" >/dev/null 2>&1
            ;;
        libcrypto) legacy_ed25519 "${checksum_file}" "${signature_file}" >/dev/null 2>&1 ;;
    esac
}
if [ -n "${ARCHIVE_PATH}" ]; then
    [ -f "${ARCHIVE_PATH}" ] || fail "archive not found: ${ARCHIVE_PATH}"
    ARCHIVE_PATH=$(CDPATH= cd -- "$(dirname -- "${ARCHIVE_PATH}")" && pwd)/$(basename -- "${ARCHIVE_PATH}")
    archive_name=$(basename -- "${ARCHIVE_PATH}")
    case "${archive_name}" in
        *-linux-${ARCH}.tar.gz) ;;
        *-linux-amd64.tar.gz|*-linux-arm64.tar.gz)
            fail "archive architecture does not match this ${ARCH} host"
            ;;
        *) fail "archive name must end in -linux-${ARCH}.tar.gz" ;;
    esac
    adjacent_checksum=$(dirname -- "${ARCHIVE_PATH}")/SHA256SUMS
    if [ -z "${EXPECTED_SHA256}" ] && [ -f "${adjacent_checksum}" ]; then
        cp "${adjacent_checksum}" "${checksum_file}"
        if [ -f "${adjacent_checksum}.sig" ]; then
            cp "${adjacent_checksum}.sig" "${signature_file}"
        fi
    fi
else
    read_token
    metadata="${TEMP_DIR}/release.json"
    if [ "${RELEASE_VERSION}" = "latest" ]; then
        release_endpoint="https://api.github.com/repos/${REPOSITORY}/releases/latest"
    else
        case "${RELEASE_VERSION}" in
            v*) release_tag=${RELEASE_VERSION} ;;
            *) release_tag=v${RELEASE_VERSION} ;;
        esac
        release_endpoint="https://api.github.com/repos/${REPOSITORY}/releases/tags/${release_tag}"
    fi
    log "Reading release information from ${REPOSITORY}."
    if ! curl_to_file "${metadata}" "application/vnd.github+json" "${release_endpoint}"; then
        fail "unable to read the GitHub Release; verify the repository, version, and network connection"
    fi
    asset_url=$(release_asset suffix "-linux-${ARCH}.tar.gz" url)
    archive_name=$(release_asset suffix "-linux-${ARCH}.tar.gz" name)
    [ -n "${asset_url}" ] ||
        fail "release has no Linux ${ARCH} archive"
    case "${archive_name}" in
        *[!A-Za-z0-9_.-]*|""|.*) fail "release contains an invalid archive filename" ;;
    esac

    if [ -z "${EXPECTED_SHA256}" ]; then
        checksum_url=$(release_asset exact SHA256SUMS url)
        signature_url=$(release_asset exact SHA256SUMS.sig url)
        [ -n "${checksum_url}" ] && [ -n "${signature_url}" ] ||
            fail "release is missing SHA256SUMS or SHA256SUMS.sig"
        curl_to_file "${checksum_file}" "application/octet-stream" "${checksum_url}"
        curl_to_file "${signature_file}" "application/octet-stream" "${signature_url}"
    fi

    ARCHIVE_PATH="${TEMP_DIR}/${archive_name}"
    log "Downloading ${archive_name}."
    curl_to_file "${ARCHIVE_PATH}" "application/octet-stream" "${asset_url}"
    if [ "${EXISTING}" = 1 ] && run_root test -e /var/lib/xirang/admin.token; then
        case "${ARCH}" in amd64) peer=arm64 ;; arm64) peer=amd64 ;; esac
        peer_name=${archive_name%-linux-*}-linux-${peer}.tar.gz
        peer_url=$(release_asset exact "${peer_name}" url)
        if [ -n "${peer_url}" ]; then
            curl_to_file "${TEMP_DIR}/${peer_name}" "application/octet-stream" "${peer_url}"
        fi
    fi
fi

# The signature is what distinguishes a genuine release from a substituted one.
# It is required whenever trust rests on the downloaded manifest; passing
# --sha256 establishes the same trust out of band and takes its place.
if [ -z "${EXPECTED_SHA256}" ]; then
    [ -s "${signature_file}" ] ||
        fail "release is not signed; publish SHA256SUMS.sig alongside it, or pass --sha256 with a digest you trust"
    load_verifier
    verify_release_signature ||
        fail "SHA256SUMS signature does not match the XIRANG release signing key; do not install this package"
    log "Release signature verified."
fi

case "${EXPECTED_SHA256}" in
    "")
        [ -f "${checksum_file}" ] ||
            fail "no trusted checksum found; provide --sha256 or an adjacent SHA256SUMS"
        EXPECTED_SHA256=$(awk -v file="${archive_name}" '
            $2 == file || $2 == "*" file ||
            $2 == "dist/" file || $2 == "*dist/" file {
                print $1
                exit
            }
        ' "${checksum_file}")
        [ -n "${EXPECTED_SHA256}" ] ||
            fail "SHA256SUMS has no entry for ${archive_name}"
        ;;
esac

case "${EXPECTED_SHA256}" in
    *[!0-9A-Fa-f]*|"")
        fail "expected SHA-256 must contain exactly 64 hexadecimal characters"
        ;;
esac
[ "${#EXPECTED_SHA256}" -eq 64 ] ||
    fail "expected SHA-256 must contain exactly 64 hexadecimal characters"

actual_sha256=$(sha256sum "${ARCHIVE_PATH}" | awk '{print $1}')
expected_lower=$(printf '%s' "${EXPECTED_SHA256}" | tr 'A-F' 'a-f')
[ "${actual_sha256}" = "${expected_lower}" ] ||
    fail "checksum mismatch for ${archive_name}"
log "SHA-256 verified."

if ! tar -tzf "${ARCHIVE_PATH}" | awk '
    /^\// || /(^|\/)\.\.(\/|$)/ { unsafe = 1 }
    END { exit unsafe }
'; then
    fail "archive contains an unsafe path"
fi
if ! tar -tvzf "${ARCHIVE_PATH}" | awk '
    substr($0, 1, 1) != "d" && substr($0, 1, 1) != "-" { unsafe = 1 }
    END { exit unsafe }
'; then
    fail "archive contains links or special files"
fi

extract_dir="${TEMP_DIR}/payload"
mkdir -p "${extract_dir}"
tar -xzf "${ARCHIVE_PATH}" -C "${extract_dir}"
package_root=$(find "${extract_dir}" -mindepth 1 -maxdepth 1 -type d \
    -name "xirang-*-linux-${ARCH}" -print | sed -n '1p')
[ -n "${package_root}" ] || fail "release archive has an unexpected layout"
package_root_count=$(find "${extract_dir}" -mindepth 1 -maxdepth 1 -type d \
    -name "xirang-*-linux-${ARCH}" -print | wc -l)
[ "${package_root_count}" -eq 1 ] ||
    fail "release archive must contain exactly one package directory"
[ ! -L "${package_root}/deploy/install/install.sh" ] ||
    fail "release installer must not be a symbolic link"
[ -x "${package_root}/deploy/install/install.sh" ] ||
    fail "release archive is missing deploy/install/install.sh"

log "Installing ${archive_name}."
if [ -n "${DESTDIR_VALUE}" ]; then
    DESTDIR="${DESTDIR_VALUE}" SOURCE_DIR="${package_root}" \
        XIRANG_NONINTERACTIVE=1 sh "${package_root}/deploy/install/install.sh"
else
    run_root env \
        SOURCE_DIR="${package_root}" \
        XIRANG_SKIP_DEPENDENCIES="${SKIP_DEPENDENCIES}" \
        XIRANG_PREPARE_UPDATER="${PREPARE_UPDATER}" \
        XIRANG_UPGRADE="${UPGRADE}" XIRANG_ARCHIVE="${ARCHIVE_PATH}" \
        XIRANG_NONINTERACTIVE="${NONINTERACTIVE}" \
        XIRANG_NFS_CLIENT_ONLY="${XIRANG_NFS_CLIENT_ONLY:-0}" \
        sh "${package_root}/deploy/install/install.sh"
fi

if [ "${EXISTING}" = 1 ]; then exit 0; fi
if [ "${NONINTERACTIVE}" -eq 1 ]; then
    log "Package installation completed. Run the service setup manually."
else
    log "XIRANG installation completed."
fi
