#!/bin/sh
set -eu

PREFIX=${PREFIX:-/usr/local}
DESTDIR=${DESTDIR:-}
SOURCE_DIR=${SOURCE_DIR:-$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)}
DEFAULT_SHARED_PATH=/srv/xirang/XirangShare

create_service_user() {
    account=$1
    home=$2
    if id "${account}" >/dev/null 2>&1; then
        return
    fi
    task_shell=/bin/false
    if command -v nologin >/dev/null 2>&1; then
        task_shell=$(command -v nologin)
    fi
    if command -v useradd >/dev/null 2>&1; then
        useradd --system --no-create-home --home-dir "${home}" --shell "${task_shell}" "${account}"
    elif command -v adduser >/dev/null 2>&1; then
        adduser -S -D -H -h "${home}" -s "${task_shell}" "${account}"
    else
        echo "Unable to create ${account}: install useradd or adduser" >&2
        exit 1
    fi
}

service_configured() {
    if command -v systemctl >/dev/null 2>&1; then
        systemctl is-enabled --quiet "$1.service" && systemctl is-active --quiet "$1.service"
    else
        [ -L "/etc/runlevels/default/$1" ] && rc-service "$1" status >/dev/null 2>&1
    fi
}

# A successful start of a Type=simple unit can precede an exec failure.
# The Agent pulls in both timers via Wants; they need not be enabled on
# their own. Probe each separately (is-active with multiple units means ANY).
check_managed_startup() (
    stable=0
    attempt=0
    while [ "${attempt}" -lt 10 ]; do
        pending=
        if ! service_configured xirang-agent; then
            pending=xirang-agent.service
        elif command -v systemctl >/dev/null 2>&1; then
            for unit in xirang-compute-accounts.timer xirang-native-update.timer; do
                if ! systemctl is-active --quiet "${unit}"; then
                    pending=${unit}
                    break
                fi
            done
        fi
        if [ -z "${pending}" ]; then
            if [ "${stable}" = 1 ]; then
                return 0
            fi
            stable=1
        else
            stable=0
            failed=${pending}
        fi
        attempt=$((attempt + 1))
        sleep 1
    done
    echo "Managed-node startup not confirmed. Check ${failed:-xirang-agent.service} and its service log. Preserve the current enrollment." >&2
    return 1
)

show_node_ssh_setup() (
    echo "For Web terminals, set the node's management address and SSH user in the controller."
    host_key=/etc/ssh/ssh_host_ed25519_key.pub
    if [ -s "${host_key}" ] && fingerprint=$(ssh-keygen -lf "${host_key}" -E sha256); then
        printf 'Node SSH host fingerprint: %s\n' "$(printf '%s\n' "${fingerprint}" | awk 'NR==1 {print $2}')"
        echo "Verify this fingerprint, then pin ${host_key} on the controller with xirang-pin-node-host (see the deployment guide)."
    else
        echo "Check the SSH host key on this node and configure the controller's trusted hosts before opening a terminal." >&2
    fi
)

prepare_controller_ssh() {
    host_key=/etc/ssh/ssh_host_ed25519_key.pub
    host_public_key=
    if [ -s "${host_key}" ]; then
        host_public_key=$(awk 'NR == 1 && $1 == "ssh-ed25519" { print $1, $2 }' "${host_key}")
    fi
    sudo -u xirang -- sh -s -- "$1" "${host_public_key}" <<'SSH_SETUP'
    set -eu
    umask 077
    if ! command -v flock >/dev/null 2>&1; then
        echo "Controller SSH setup requires flock from util-linux or the equivalent host package." >&2
        exit 1
    fi
    ssh_dir=/var/lib/xirang/ssh
    controller_key="${ssh_dir}/id_ed25519"
    known_hosts="${ssh_dir}/known_hosts"
    if [ -L "${ssh_dir}" ] || [ -L "${controller_key}" ] ||
       [ -L "${controller_key}.pub" ] || [ -L "${known_hosts}" ]; then
        echo "Controller SSH setup requires regular files under ${ssh_dir}." >&2
        return 1
    fi
    mkdir -p -m 0700 "${ssh_dir}"
    chmod 0700 "${ssh_dir}"
    exec 9< "${ssh_dir}"
    flock -x 9
    if [ ! -e "${controller_key}" ]; then
        if [ -e "${controller_key}.pub" ]; then
            echo "The controller SSH public key exists without its private key. Restore the private key before setup." >&2
            return 1
        fi
        key_stage=$(mktemp -d "${ssh_dir}/.prepare.XXXXXX")
        trap 'rm -rf "${key_stage}"' EXIT
        trap 'exit 130' HUP INT TERM
        ssh-keygen -q -t ed25519 -N '' -C 'XIRANG controller file access' -f "${key_stage}/key"
        ln "${key_stage}/key" "${controller_key}"
        rm -rf "${key_stage}"
        trap - EXIT HUP INT TERM
    fi
    if [ ! -e "${controller_key}.pub" ]; then
        controller_public_key=$(ssh-keygen -y -P '' -f "${controller_key}")
        (set -C; printf '%s\n' "${controller_public_key}" > "${controller_key}.pub")
        chmod 0644 "${controller_key}.pub"
    fi

    # Pin the controller's own server identity using the locally installed
    # OpenSSH host key, before the file runner selects a verified address.
    if [ -n "$2" ] && ! ssh-keygen -F "$1" -f "${known_hosts}" >/dev/null 2>&1; then
        printf '%s %s\n' "$1" "$2" >> "${known_hosts}"
        chmod 0600 "${known_hosts}"
    fi
SSH_SETUP
}

check_existing_deployment() {
    echo "Existing Agent identity preserved."
    if [ ! -s /var/lib/xirang-agent/state.json ]; then
        echo "The existing Agent state file is empty or unreadable; restore its saved enrollment before starting the Agent." >&2
        return 1
    fi
    if [ -f /etc/xirang/xirangd.env ] || [ -f /var/lib/xirang/admin.token ]; then
        if service_configured xirangd && service_configured xirang-agent; then
            echo "Controller and Agent services are running and configured for boot."
            return 0
        fi
        echo "Existing controller setup needs recovery. Start the controller, verify the enrolled local node has management and storage roles and SSH file access, then enable and start the Agent. See the deployment guide." >&2
        return 1
    fi
    if service_configured xirang-agent; then
        echo "The managed Agent service is running and configured for boot."
        return 0
    fi
    echo "Existing managed-node setup needs recovery. Inspect the xirang-agent service log, then enable and start the Agent with its current identity." >&2
    return 1
}

# An upgrade must never fall through to initial provisioning or copy over a
# running installation before the operator has seen the version comparison.
if [ -z "${DESTDIR}" ] && [ "$(id -u)" -eq 0 ]; then
    if [ -e /var/lib/xirang/admin.token ] || [ -L /var/lib/xirang/admin.token ]; then
        exec /usr/bin/python3 -I "${SOURCE_DIR}/deploy/install/upgrade.py" controller \
            "${SOURCE_DIR}" "${XIRANG_ARCHIVE:-${SOURCE_DIR}.tar.gz}" \
            "${XIRANG_UPGRADE:-0}" "${XIRANG_NONINTERACTIVE:-0}"
    fi
    if [ -e /var/lib/xirang-agent/state.json ] || [ -L /var/lib/xirang-agent/state.json ]; then
        check_existing_deployment
        if [ "${XIRANG_PREPARE_UPDATER:-0}" = 1 ]; then
            exec /usr/bin/python3 -I "${SOURCE_DIR}/deploy/install/upgrade.py" prepare "${SOURCE_DIR}"
        fi
        "${SOURCE_DIR}/bin/xirang-agent" version
        echo "Enrolled worker. Run the native installer on the controller to upgrade the cluster."
        exit 0
    fi
    /bin/sh "${SOURCE_DIR}/deploy/install/mpi.sh"
fi

shared_filesystem_type() {
    existing_path=$1
    while [ ! -e "${existing_path}" ]; do
        existing_path=$(dirname -- "${existing_path}")
    done
    findmnt -n -r -o FSTYPE --target "${existing_path}"
}

is_network_filesystem() {
    case "$1" in
        nfs*|cifs|smb*|sshfs|fuse.sshfs|ceph|glusterfs|fuse.glusterfs|9p|afs|davfs*|fuse.davfs*|lustre|gpfs) return 0 ;;
        *) return 1 ;;
    esac
}

check_artifact_directory() {
    directory=$1
    while [ "${directory}" != "/" ] && [ "${directory}" != "." ]; do
        if [ -L "${directory}" ] || { [ -e "${directory}" ] && [ ! -d "${directory}" ]; }; then
            echo "The artifact directory path conflicts with ${directory}." >&2
            return 1
        fi
        directory=$(dirname -- "${directory}")
    done
}

copy_job_artifacts() {
    if [ "${XIRANG_INSTALL_JOB_ARTIFACTS:-1}" != "1" ] || [ ! -d "${SOURCE_DIR}/deploy/job-artifacts" ]; then
        return 0
    fi
    job_artifact_root=${XIRANG_JOB_ARTIFACT_ROOT:-${DEFAULT_SHARED_PATH}/.xirang/artifacts}
    case "${job_artifact_root}/" in
        */../*|[!/]*) echo "The Job artifact destination must be an absolute path without parent traversal." >&2; return 1 ;;
    esac
    artifact_destination=${DESTDIR}${job_artifact_root}
    check_artifact_directory "${artifact_destination}"
    if [ -z "${DESTDIR}" ]; then
        if ! artifact_filesystem=$(shared_filesystem_type "${job_artifact_root}") || [ -z "${artifact_filesystem}" ]; then
            echo "Unable to identify the Job artifact destination filesystem; check findmnt from util-linux." >&2
            return 1
        fi
        if is_network_filesystem "${artifact_filesystem}"; then
            echo "Prepare Job artifacts on the storage source rather than on the mounted client path." >&2
            return 1
        fi
    fi
    (
        cd "${SOURCE_DIR}/deploy/job-artifacts"
        if [ -n "$(find . ! -type d ! -type f -print -quit)" ]; then
            echo "The packaged Job artifacts must contain only regular files and directories." >&2
            exit 1
        fi
        find . -exec sh -c '
            set -eu
            destination=$1
            shift
            for artifact do
                target=$destination/${artifact#./}
                if [ -L "$target" ]; then
                    echo "A symbolic link conflicts with Job artifact path $target." >&2
                    exit 1
                fi
                if [ -e "$target" ]; then
                    if { [ -d "$artifact" ] && [ ! -d "$target" ]; } ||
                       { [ -f "$artifact" ] && [ ! -f "$target" ]; }; then
                        echo "An existing file or directory conflicts with Job artifact path $target." >&2
                        exit 1
                    fi
                    if [ -f "$target" ] && [ "$(stat -c %h "$target")" -ne 1 ]; then
                        echo "An existing hard link conflicts with Job artifact path $target." >&2
                        exit 1
                    fi
                fi
            done
        ' sh "${artifact_destination}" {} +
        find . -type f -exec sh -c '
            set -eu
            destination=$1
            mode=$2
            shift 2
            for artifact do
                target=$destination/${artifact#./}
                if [ -f "$target" ]; then
                    if [ "$mode" = replace ]; then
                        cp "$artifact" "$target"
                    fi
                else
                    install -D -m 0755 "$artifact" "$target"
                fi
            done
        ' sh "${artifact_destination}" "${1:-replace}" {} +
    )
}

prepare_default_shared_source() {
    if ! source_filesystem=$(shared_filesystem_type "${DEFAULT_SHARED_PATH}") || [ -z "${source_filesystem}" ]; then
        echo "Unable to identify the default shared storage filesystem; check findmnt from util-linux." >&2
        return 1
    fi
    if is_network_filesystem "${source_filesystem}"; then
        # The storage host owns this mounted tree and its access policy.
        if [ ! -d "${DEFAULT_SHARED_PATH}/.xirang/builds" ]; then
            echo "Prepare the mounted default share on its storage source before setting up this controller." >&2
            return 1
        fi
        return 0
    fi
    for path in builds/sources builds/work builds/artifacts; do
        check_artifact_directory "${DEFAULT_SHARED_PATH}/.xirang/${path}"
    done
    "${PREFIX}/bin/xirang-agent" mount-helper prepare share_default "${DEFAULT_SHARED_PATH}"
    for path in . builds builds/sources builds/work builds/artifacts; do
        build_directory=${DEFAULT_SHARED_PATH}/.xirang/${path}
        if [ ! -d "${build_directory}" ]; then
            install -d -m 2770 -o xirang-task -g xirang-task "${build_directory}"
        fi
    done
    copy_job_artifacts seed
}

prepare_default_shared_target() {
    if [ ! -e "${DEFAULT_SHARED_PATH}" ] && [ ! -L "${DEFAULT_SHARED_PATH}" ]; then
        # The directory mode applies to the leaf. The creation mask covers new ancestors.
        (umask 022; mkdir -p -m 0755 "${DEFAULT_SHARED_PATH}")
    fi
    shared_parent=${DEFAULT_SHARED_PATH%/*}
    if ! sudo -n -u xirang-task -- sh -c 'test -x "$1"' sh "${shared_parent}"; then
        printf 'Worker tasks cannot traverse %s. Review its permissions or ACL before using the default shared storage.\n' "${shared_parent}" >&2
    fi
}

if [ -z "${DESTDIR}" ] && [ "$(id -u)" -eq 0 ]; then
    create_service_user xirang /var/lib/xirang
    create_service_user xirang-task /nonexistent
    create_service_user xirang-build /nonexistent
    create_service_user xirang-operator /var/lib/xirang-operator
fi

if [ -z "${DESTDIR}" ] && [ "$(id -u)" -eq 0 ] && getent group xirang-task >/dev/null 2>&1; then
    for account in xirang xirang-build; do
        if id "${account}" >/dev/null 2>&1; then
            if command -v usermod >/dev/null 2>&1; then
                usermod -a -G xirang-task "${account}"
            elif command -v addgroup >/dev/null 2>&1; then
                addgroup "${account}" xirang-task >/dev/null 2>&1 || true
            fi
        fi
    done
fi

if [ -z "${DESTDIR}" ] && [ "$(id -u)" -eq 0 ] && id xirang-task >/dev/null 2>&1; then
    for device_group in render video rdma; do
        if getent group "${device_group}" >/dev/null 2>&1; then
            if command -v usermod >/dev/null 2>&1; then
                usermod -a -G "${device_group}" xirang-task
            elif command -v addgroup >/dev/null 2>&1; then
                addgroup xirang-task "${device_group}" >/dev/null 2>&1 || true
            fi
        fi
    done
fi

install -d "${DESTDIR}${PREFIX}/bin"
install -m 0755 "${SOURCE_DIR}/bin/xirangd" "${DESTDIR}${PREFIX}/bin/xirangd"
install -m 0755 "${SOURCE_DIR}/bin/xirang-agent" "${DESTDIR}${PREFIX}/bin/xirang-agent"
install -m 0755 "${SOURCE_DIR}/bin/xirangctl" "${DESTDIR}${PREFIX}/bin/xirangctl"
install -m 0755 "${SOURCE_DIR}/bin/xirang-maint" "${DESTDIR}${PREFIX}/bin/xirang-maint"
install -m 0755 "${SOURCE_DIR}/deploy/install/pin-node-host.py" "${DESTDIR}${PREFIX}/bin/xirang-pin-node-host"
if [ -f "${SOURCE_DIR}/bin/xirang-interactive" ]; then
    install -m 0755 "${SOURCE_DIR}/bin/xirang-interactive" "${DESTDIR}${PREFIX}/bin/xirang-interactive"
    ln -sf xirang-interactive "${DESTDIR}${PREFIX}/bin/xirang-interactive-login"
fi
if [ -f "${SOURCE_DIR}/bin/xirang-mpi-adapter" ]; then
    install -m 0755 "${SOURCE_DIR}/bin/xirang-mpi-adapter" "${DESTDIR}${PREFIX}/bin/xirang-mpi-adapter"
    ln -sf xirang-mpi-adapter "${DESTDIR}${PREFIX}/bin/xirang-mpi-adapter-openmpi"
    ln -sf xirang-mpi-adapter "${DESTDIR}${PREFIX}/bin/xirang-mpi-adapter-mpich"
fi

if [ -z "${DESTDIR}" ] && [ "$(id -u)" -eq 0 ]; then
    install -d -m 0750 -o xirang -g xirang /var/lib/xirang
    install -d -m 0700 -o root -g root /var/lib/xirang-agent
    install -d -m 0711 -o root -g root /var/lib/xirang-tasks
    install -d -m 0711 -o root -g root /var/lib/xirang-build
    install -d -m 0770 -o root -g xirang /var/lib/xirang-build/locks
    build_lock=/var/lib/xirang-build/locks/$(id -u xirang-build).lock
    if [ ! -e "${build_lock}" ]; then
        install -m 0660 -o root -g xirang /dev/null "${build_lock}"
    fi
    operator_group=$(id -gn xirang-operator)
    install -d -m 0700 -o xirang-operator -g "${operator_group}" /var/lib/xirang-operator
    install -d -m 0750 -o root -g xirang /etc/xirang
fi

if [ -d "${SOURCE_DIR}/web/dist" ]; then
    install -d "${DESTDIR}${PREFIX}/share/xirang/web"
    cp -R "${SOURCE_DIR}/web/dist/." "${DESTDIR}${PREFIX}/share/xirang/web/"
    find "${DESTDIR}${PREFIX}/share/xirang/web" -type d -exec chmod 0755 {} +
    find "${DESTDIR}${PREFIX}/share/xirang/web" -type f -exec chmod 0644 {} +
elif [ -d "${SOURCE_DIR}/share/xirang/web" ]; then
    install -d "${DESTDIR}${PREFIX}/share/xirang/web"
    cp -R "${SOURCE_DIR}/share/xirang/web/." "${DESTDIR}${PREFIX}/share/xirang/web/"
    find "${DESTDIR}${PREFIX}/share/xirang/web" -type d -exec chmod 0755 {} +
    find "${DESTDIR}${PREFIX}/share/xirang/web" -type f -exec chmod 0644 {} +
fi

if [ -n "${DESTDIR}" ] ||
   { [ "${XIRANG_INSTALL_JOB_ARTIFACTS:-0}" = "1" ] && [ -n "${XIRANG_JOB_ARTIFACT_ROOT:-}" ] &&
     { [ "${XIRANG_NONINTERACTIVE:-0}" = "1" ] || [ ! -t 0 ]; }; }; then
    copy_job_artifacts
fi

if [ -d "${SOURCE_DIR}/deploy/systemd" ] && { [ -d /run/systemd/system ] || command -v systemctl >/dev/null 2>&1; }; then
    install -d "${DESTDIR}/etc/systemd/system"
    install -m 0644 "${SOURCE_DIR}"/deploy/systemd/*.service "${DESTDIR}/etc/systemd/system/"
    if [ -f "${SOURCE_DIR}/deploy/systemd/xirang-mount-order" ]; then
        install -D -m 0755 "${SOURCE_DIR}/deploy/systemd/xirang-mount-order" "${DESTDIR}/usr/local/lib/systemd/system-generators/xirang-mount-order"
        install -D -m 0644 "${SOURCE_DIR}/deploy/ssh/xirang-managed-sshd.conf" "${DESTDIR}/usr/lib/tmpfiles.d/xirang-managed-sshd.conf"
        if [ -z "${DESTDIR}" ]; then
            systemd-tmpfiles --create xirang-managed-sshd.conf
        fi
    fi
    if [ -f "${SOURCE_DIR}/deploy/systemd/xirang-native-update.timer" ]; then
        install -m 0644 "${SOURCE_DIR}/deploy/systemd/xirang-native-update.timer" "${DESTDIR}/etc/systemd/system/"
    fi
    if [ -f "${SOURCE_DIR}/deploy/systemd/xirang-compute-accounts.timer" ]; then
        install -m 0644 "${SOURCE_DIR}/deploy/systemd/xirang-compute-accounts.timer" "${DESTDIR}/etc/systemd/system/"
        install -d -m 0755 "${DESTDIR}/etc/ssh/sshd_config.d"
        install -m 0644 "${SOURCE_DIR}/deploy/ssh/00-xirang-compute-accounts.conf" "${DESTDIR}/etc/ssh/sshd_config.d/"
        if [ -z "${DESTDIR}" ] && command -v sshd >/dev/null 2>&1; then
            sshd -t
            for ssh_service in ssh.service sshd.service; do
                if systemctl is-active --quiet "${ssh_service}"; then
                    systemctl reload "${ssh_service}"
                    break
                fi
            done
        fi
    fi
elif [ -d "${SOURCE_DIR}/deploy/openrc" ]; then
    install -d "${DESTDIR}/etc/init.d"
    install -m 0755 "${SOURCE_DIR}"/deploy/openrc/* "${DESTDIR}/etc/init.d/"
fi
if [ -d "${SOURCE_DIR}/deploy/config" ]; then
    # Re-running install -d without a mode widens the live 0750 directory.
    if [ ! -d "${DESTDIR}/etc/xirang" ]; then
        install -d -m 0750 "${DESTDIR}/etc/xirang"
    fi
    install -m 0640 "${SOURCE_DIR}"/deploy/config/*.example "${DESTDIR}/etc/xirang/"
fi

if [ -z "${DESTDIR}" ] && [ "$(id -u)" -eq 0 ] && command -v systemctl >/dev/null 2>&1; then
    # time-sync.target orders consumers only when a provider delays the target.
    # Do not start this wait here: an explicitly offline staged install may not
    # have NTP access yet. The enabled unit waits on subsequent system boots.
    if systemctl is-active --quiet systemd-timesyncd.service && \
       systemctl cat systemd-time-wait-sync.service >/dev/null 2>&1; then
        systemctl enable systemd-time-wait-sync.service
    fi
    # Fail before enrolling/starting an Agent with missing NFS tools or a
    # privileged executable below a user-writable directory. Custom software
    # locations need a protected root-owned runtime for the system service.
    if [ -d /run/systemd/system ]; then
        if [ "${XIRANG_NFS_CLIENT_ONLY:-0}" = "1" ]; then
            "${PREFIX}/bin/xirang-agent" mount-check
        else
            "${PREFIX}/bin/xirang-agent" mount-check --export
        fi
    fi
    "${PREFIX}/bin/xirang-agent" mount-helper policy-authorize default-share "${DEFAULT_SHARED_PATH}"
    if [ -f /etc/fstab ]; then
        awk '/# xirang:[A-Za-z0-9_-]+$/ { id=$NF; sub(/^xirang:/, "", id); print id, $2 }' /etc/fstab |
        while read -r policy_id policy_path; do
            "${PREFIX}/bin/xirang-agent" mount-helper policy-authorize "${policy_id}-mount" "${policy_path}"
        done
    fi
fi

echo "Installed XIRANG under ${DESTDIR}${PREFIX}"
echo "Review /etc/xirang environment files and enable the matching systemd or OpenRC services."

if [ -z "${DESTDIR}" ] && [ "$(id -u)" -eq 0 ] && [ -t 0 ] && [ "${XIRANG_NONINTERACTIVE:-0}" != "1" ]; then
    if ! command -v systemctl >/dev/null 2>&1 &&
       { ! command -v rc-service >/dev/null 2>&1 || ! command -v rc-update >/dev/null 2>&1; }; then
        echo "Guided setup requires systemd or OpenRC service management." >&2
        exit 1
    fi
    printf "Deploy this machine as a controller or managed node? [controller/node]: "
    read -r deployment_role
    case "${deployment_role}" in
        controller)
            printf "Controller IP address used by managed nodes: "
            read -r controller_ip
            if [ -z "${controller_ip}" ]; then
                echo "Controller IP address is required." >&2
                exit 2
            fi
            controller_host=${controller_ip}
            case "${controller_ip}" in
                *:*) controller_host="[${controller_ip}]" ;;
            esac
            prepare_controller_ssh "${controller_ip}"
            prepare_default_shared_source
            umask 027
            {
                printf "XIRANGD_ARGS=\"-tls-host=%s -agent-listen=:8444 -discovery-controller-url=https://%s:8899\"\n" \
                    "${controller_ip}" "${controller_host}"
            } > /etc/xirang/xirangd.env
            chmod 0640 /etc/xirang/xirangd.env
            if command -v systemctl >/dev/null 2>&1; then
                systemctl daemon-reload
                systemctl enable --now xirangd
            elif command -v rc-update >/dev/null 2>&1; then
                rc-update add xirangd default
                rc-service xirangd start
            fi
            controller_url="https://${controller_host}:8899"
            attempts=0
            until "${PREFIX}/bin/xirangctl" \
                -server="${controller_url}" \
                -ca-file=/var/lib/xirang/pki/ca.crt \
                -token-file=/var/lib/xirang/admin.token \
                status >/dev/null 2>&1; do
                attempts=$((attempts + 1))
                if [ "${attempts}" -ge 30 ]; then
                    echo "Controller did not become ready in time." >&2
                    exit 1
                fi
                sleep 1
            done
            token_json=$("${PREFIX}/bin/xirangctl" \
                -server="${controller_url}" \
                -ca-file=/var/lib/xirang/pki/ca.crt \
                -token-file=/var/lib/xirang/admin.token \
                token create -name "local controller Agent" -ttl=15m -max-uses=1 -require-approval=false)
            enrollment_token=$(printf "%s\n" "${token_json}" | sed -n 's/^[[:space:]]*"secret":[[:space:]]*"\([^"]*\)".*/\1/p')
            if [ -z "${enrollment_token}" ]; then
                echo "Unable to create local controller Agent enrollment token." >&2
                exit 1
            fi
            umask 077
            token_path=$(mktemp /etc/xirang/.enroll.XXXXXX)
            trap 'rm -f "${token_path}"' EXIT
            trap 'exit 130' HUP INT TERM
            printf "%s\n" "${enrollment_token}" > "${token_path}"
            enrollment_result=$("${PREFIX}/bin/xirang-agent" enroll \
                -server="${controller_url}" \
                -ca-file=/var/lib/xirang/pki/ca.crt \
                -state-dir=/var/lib/xirang-agent \
                -token-file="${token_path}")
            rm -f "${token_path}"
            trap - EXIT HUP INT TERM
            controller_node_id=$(printf "%s\n" "${enrollment_result}" | sed -n 's/^enrolled node \([^;]*\);.*/\1/p')
            if [ -z "${controller_node_id}" ]; then
                echo "Unable to identify the local controller Agent after enrollment." >&2
                exit 1
            fi
            controller_ssh_user=${SUDO_USER:-root}
            if ! id "${controller_ssh_user}" >/dev/null 2>&1; then
                echo "Unable to configure controller SSH identity ${controller_ssh_user}." >&2
                exit 1
            fi
            controller_home=$(getent passwd "${controller_ssh_user}" | awk -F: '{print $6}')
            if [ -z "${controller_home}" ] || [ ! -d "${controller_home}" ]; then
                echo "Controller SSH account requires an existing home directory." >&2
                exit 1
            fi
            controller_public_key=$(sudo -u xirang -- cat /var/lib/xirang/ssh/id_ed25519.pub)
            sudo -u "${controller_ssh_user}" -- sh -s -- "${controller_home}" "${controller_public_key}" <<'AUTHORIZE_CONTROLLER'
            set -eu
            umask 077
            mkdir -p -m 0700 "$1/.ssh"
            chmod 0700 "$1/.ssh"
            touch "$1/.ssh/authorized_keys"
            if ! grep -qxF "$2" "$1/.ssh/authorized_keys"; then
                printf '%s\n' "$2" >> "$1/.ssh/authorized_keys"
            fi
            chmod 0600 "$1/.ssh/authorized_keys"
AUTHORIZE_CONTROLLER
            sudoers_path=/etc/sudoers.d/xirang-mount-helper
            # Mount/export mutations now use the opt-in Agent mTLS capability.
            # SSH remains a trusted-administrator path for file data and stats.
            [ -d /etc/sudoers.d ] || install -d -m 0750 /etc/sudoers.d
            sudoers_stage=$(mktemp /etc/sudoers.d/.xirang-mount-helper.XXXXXX)
            trap 'rm -f "${sudoers_stage}"' EXIT
            trap 'exit 130' HUP INT TERM
            for file_action in stats file-list file-read file-write file-mkdir file-rename file-delete; do
                printf "%s ALL=(root) NOPASSWD: %s/bin/xirang-agent mount-helper %s *\n" \
                    "${controller_ssh_user}" "${PREFIX}" "${file_action}" >> "${sudoers_stage}"
            done
            chmod 0440 "${sudoers_stage}"
            visudo -cf "${sudoers_stage}" >/dev/null
            mv -f "${sudoers_stage}" "${sudoers_path}"
            trap - EXIT HUP INT TERM
            "${PREFIX}/bin/xirangctl" \
                -server="${controller_url}" \
                -ca-file=/var/lib/xirang/pki/ca.crt \
                -token-file=/var/lib/xirang/admin.token \
                node-configure "${controller_node_id}" \
                -roles=management,storage \
                -management-address="${controller_ip}" \
                -ssh-user="${controller_ssh_user}"
            if command -v systemctl >/dev/null 2>&1; then
                systemctl enable --now xirang-agent
            elif command -v rc-update >/dev/null 2>&1; then
                rc-update add xirang-agent default
                rc-service xirang-agent start
            fi
            echo "Controller deployment completed."
            echo "Open https://${controller_host}:8899 to create the first administrator."
            ;;
        node|worker)
            prepare_default_shared_target
            wait_for_approval=0
            printf "Join now with controller IP and token, or wait for Web approval? [direct/wait]: "
            read -r enrollment_mode
            case "${enrollment_mode}" in
                direct)
                    printf "Controller IP address: "
                    read -r controller_ip
                    if [ -z "${controller_ip}" ]; then
                        echo "Controller IP address is required." >&2
                        exit 2
                    fi
                    controller_host=${controller_ip}
                    case "${controller_ip}" in
                        *:*) controller_host="[${controller_ip}]" ;;
                    esac
                    controller_url="https://${controller_host}:8899"
                    umask 077
                    token_path=$(mktemp /etc/xirang/.enroll.XXXXXX)
                    trap 'stty echo 2>/dev/null || true; rm -f "${token_path}"' EXIT
                    trap 'exit 130' HUP INT TERM
                    printf "Cluster join token: "
                    stty -echo
                    read -r enrollment_token
                    stty echo
                    printf "\n"
                    printf "%s\n" "${enrollment_token}" > "${token_path}"
                    "${PREFIX}/bin/xirang-agent" enroll \
                        -server="${controller_url}" \
                        -ca-file=auto \
                        -state-dir=/var/lib/xirang-agent \
                        -token-file="${token_path}"
                    rm -f "${token_path}"
                    trap - EXIT HUP INT TERM
                    ;;
                wait)
                    wait_for_approval=1
                    echo "The Agent will wait on TLS bootstrap port 8844."
                    echo "In the controller Web console, enter this node's IP and approve it with the one-time code printed below."
                    ;;
                *)
                    echo "Unknown managed-node enrollment mode." >&2
                    exit 2
                    ;;
            esac
            if command -v systemctl >/dev/null 2>&1; then
                systemctl daemon-reload
                systemctl enable --now xirang-agent
            elif command -v rc-update >/dev/null 2>&1; then
                rc-update add xirang-agent default
                rc-service xirang-agent start
            fi
            check_managed_startup
            if [ "${wait_for_approval}" -eq 1 ]; then
                pairing_code_file=/var/lib/xirang-agent/.bootstrap-pairing-code
                pairing_wait=0
                while [ ! -s "${pairing_code_file}" ] && [ "${pairing_wait}" -lt 10 ]; do
                    sleep 1
                    pairing_wait=$((pairing_wait + 1))
                done
                if [ -s "${pairing_code_file}" ]; then
                    printf "One-time Agent pairing code: %s\n" "$(tr -d '\r\n' < "${pairing_code_file}")"
                    echo "Managed Agent is awaiting Web approval."
                else
                    echo "The pairing code is not ready; inspect the xirang-agent service log." >&2
                    exit 1
                fi
            else
                echo "Local Agent started."
            fi
            echo "After enrollment, confirm the node is ready and check the mount scope of restricted shares."
            show_node_ssh_setup
            ;;
        *)
            echo "Unknown deployment role; installation is complete but no service was enrolled." >&2
            exit 2
            ;;
    esac
fi
