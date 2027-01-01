#!/usr/bin/env bash
# First-time setup for Falcon Static Site Manager.
#
# Run as the unprivileged user that will run the service, from any directory:
#   ./first_time_install.sh
#
# Options:
#   --no-systemd   skip installing the systemd unit
#
# Safe to re-run: it never overwrites an existing .env and only creates what is
# missing, including web_root and the dashboard log file, and takes ownership of the
# Caddyfile if this user cannot write it. It builds the falcon-ssm binary when Go is
# installed; otherwise a prebuilt binary must be next to this script. The systemd unit,
# web_root, Caddyfile ownership and (if needed) the log file use sudo, so you may be
# prompted. The unit is enabled but not started. Other privileged host setup (sudoers, Tailscale)
# is not done here; the steps are printed at the end.
set -euo pipefail

APP_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CONFIG_PATH="${SSM_CONFIG:-${APP_DIR}/config.ini}"
BINARY="${APP_DIR}/falcon-ssm"
ENV_FILE="${APP_DIR}/.env"
UNIT_NAME="falcon-ssm.service"
BUILD_UNIT_NAME="falcon-ssm-build.service"
INSTALL_SYSTEMD=1

for argument in "$@"; do
    case "${argument}" in
        --no-systemd) INSTALL_SYSTEMD=0 ;;
        *) printf 'ERROR: unknown option: %s\n' "${argument}" >&2; exit 1 ;;
    esac
done

log() { printf '==> %s\n' "$*"; }
warn() { printf 'WARNING: %s\n' "$*" >&2; }
die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

if [[ "${EUID}" -eq 0 ]]; then
    die "do not run as root; run as the user that will own the service"
fi

[[ -f "${CONFIG_PATH}" ]] || die "config file not found: ${CONFIG_PATH}"
CONFIG_ABS="$(cd "$(dirname "${CONFIG_PATH}")" && pwd)/$(basename "${CONFIG_PATH}")"

# Read a value from config.ini: config_value <section> <key>
config_value() {
    awk -v section="[$1]" -v key="$2" '
        { gsub(/^[ \t]+|[ \t\r]+$/, "") }
        /^[;#]/ { next }
        /^\[/ { in_section = ($0 == section); next }
        in_section && (position = index($0, "=")) {
            name = substr($0, 1, position - 1)
            value = substr($0, position + 1)
            sub(/[ \t]+$/, "", name)
            sub(/^[ \t]+/, "", value)
            if (name == key) { print value; exit }
        }
    ' "${CONFIG_PATH}"
}

if command -v go >/dev/null 2>&1 && [[ -f "${APP_DIR}/go.mod" ]]; then
    log "Building ${BINARY}"
    (cd "${APP_DIR}" && CGO_ENABLED=0 go build -trimpath -o "${BINARY}" .) || die "build failed"
elif [[ -x "${BINARY}" ]]; then
    log "Using the existing ${BINARY}"
else
    die "install Go, or copy a prebuilt falcon-ssm binary to ${BINARY}"
fi

if [[ -f "${ENV_FILE}" ]]; then
    log ".env already exists; leaving it untouched"
else
    log "Creating ${ENV_FILE} with a generated SSM_SECRET_KEY"
    secret_key="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
    (
        umask 077
        sed "s/^SSM_SECRET_KEY=.*/SSM_SECRET_KEY=${secret_key}/" "${APP_DIR}/.env.example" > "${ENV_FILE}"
    )
    chmod 600 "${ENV_FILE}"
fi

log "Checking directories from ${CONFIG_PATH}"
backup_dir="$(config_value caddy backup_dir)"
if [[ -n "${backup_dir}" && ! -d "${backup_dir}" ]]; then
    if mkdir -p "${backup_dir}" 2>/dev/null; then
        chmod 700 "${backup_dir}"
    else
        warn "could not create ${backup_dir}; run: sudo install -d -o $(id -un) -m 700 ${backup_dir}"
    fi
fi

caddy_binary="$(config_value caddy caddy_binary)"
[[ -x "${caddy_binary}" ]] || warn "caddy binary not found at ${caddy_binary}; install Caddy or fix [caddy] caddy_binary"

web_root="$(config_value caddy web_root)"
if [[ -n "${web_root}" && ! -d "${web_root}" ]]; then
    log "Creating ${web_root} (sudo)"
    sudo install -d -o "$(id -un)" -g "$(id -gn)" -m 755 "${web_root}" \
        || warn "could not create ${web_root}; run: sudo install -d -o $(id -un) -g $(id -gn) -m 755 ${web_root}"
fi

# Deployments need a folder that only this user can read.
work_dir="$(config_value deploy work_dir)"
work_dir="${work_dir:-/var/lib/falcon-ssm}"
if [[ ! -d "${work_dir}" ]]; then
    log "Creating ${work_dir} (sudo)"
    sudo install -d -o "$(id -un)" -g "$(id -gn)" -m 700 "${work_dir}" \
        || warn "could not create ${work_dir}; run: sudo install -d -o $(id -un) -g $(id -gn) -m 700 ${work_dir}"
fi

# The app rewrites the Caddyfile in place, so only the file needs to be owned
# by this user; the mode (and group, which Caddy reads) is left alone.
caddyfile="$(config_value caddy caddyfile)"
if [[ -n "${caddyfile}" && -f "${caddyfile}" && ! -w "${caddyfile}" ]]; then
    log "Giving $(id -un) ownership of ${caddyfile} (sudo)"
    sudo chown "$(id -un)" "${caddyfile}" \
        || warn "could not change owner of ${caddyfile}; run: sudo chown $(id -un) ${caddyfile}"
fi

# The dashboard tails this file; create it if missing so the tail does not fail.
log_file="$(config_value dashboard log_file)"
if [[ -n "${log_file}" && ! -e "${log_file}" ]]; then
    if [[ ! -d "$(dirname "${log_file}")" ]]; then
        warn "log directory does not exist, not creating ${log_file}: $(dirname "${log_file}")"
    else
        log "Creating ${log_file}"
        touch "${log_file}" 2>/dev/null || sudo touch "${log_file}" \
            || warn "could not create ${log_file}; run: sudo touch ${log_file}"
    fi
fi

for check in "caddy caddyfile" "caddy site_log_dir"; do
    read -r section key <<<"${check}"
    path="$(config_value "${section}" "${key}")"
    [[ -n "${path}" && -e "${path}" ]] || warn "[${section}] ${key} does not exist: ${path}"
done

# Render a unit template from deploy/ and install it: install_unit <unit name>
install_unit() {
    local content rendered
    content="$(<"${APP_DIR}/deploy/$1")"
    content="${content//@APP_DIR@/${APP_DIR}}"
    content="${content//@CONFIG_PATH@/${CONFIG_ABS}}"
    content="${content//@CADDYFILE@/${caddyfile}}"
    content="${content//@WORK_DIR@/${work_dir}}"
    content="${content//@SERVICE_USER@/$(id -un)}"
    content="${content//@SERVICE_GROUP@/$(id -gn)}"
    rendered="$(mktemp)"
    printf '%s\n' "${content}" > "${rendered}"
    log "Installing /etc/systemd/system/$1 (sudo)"
    local result=0
    sudo install -m 644 -o root -g root "${rendered}" "/etc/systemd/system/$1" || result=1
    rm -f "${rendered}"
    return "${result}"
}

# Install both units. The service is enabled, not started, so config.ini can be
# reviewed first. The build unit is only started by the app. Sets UNIT_INSTALLED=1
# on success.
UNIT_INSTALLED=0
install_systemd_units() {
    if [[ ! -d /run/systemd/system ]] || ! command -v systemctl >/dev/null 2>&1; then
        warn "systemd not detected; skipping unit install"
        return 0
    fi
    if ! command -v sudo >/dev/null 2>&1; then
        warn "sudo not found; skipping unit install"
        return 0
    fi

    # The units embed these paths unquoted; systemd would split on whitespace
    # and expand % and $, so refuse anything outside a conservative set.
    local unsafe_pattern='[^A-Za-z0-9._/@+,=-]'
    local path
    for path in "${APP_DIR}" "${CONFIG_ABS}" "${caddyfile}" "${work_dir}"; do
        if [[ "${path}" != /* || "${path}" =~ ${unsafe_pattern} ]]; then
            warn "path is not absolute or contains whitespace or special characters; skipping unit install: ${path}"
            return 0
        fi
    done

    if install_unit "${UNIT_NAME}" \
        && install_unit "${BUILD_UNIT_NAME}" \
        && sudo systemctl daemon-reload \
        && sudo systemctl enable "${UNIT_NAME}"; then
        UNIT_INSTALLED=1
    else
        warn "systemd unit install failed; see the manual steps below"
    fi
}

if [[ "${INSTALL_SYSTEMD}" -eq 1 ]]; then
    install_systemd_units
fi

port="$(config_value server port)"
host="$(config_value server host)"
caddy_user="$(config_value caddy caddy_user)"
systemctl_binary="$(config_value caddy systemctl_binary)"
caddy_user="${caddy_user:-caddy}"
if [[ "${UNIT_INSTALLED}" -eq 1 ]]; then
    service_step="Start the service (unit installed and enabled): sudo systemctl start ${UNIT_NAME}"
else
    service_step="Install the units in ${APP_DIR}/deploy (fill in the @placeholders@), or try it now: cd ${APP_DIR} && ${BINARY}"
fi
cat <<EOF

Falcon SSM is installed in ${APP_DIR}

Remaining steps (need root, not done by this script):
  1. Review ${CONFIG_PATH} (manager_domain, paths). In ${ENV_FILE}, set ADMIN_USERNAME and
     replace the ADMIN_PASSWORD_HASH line with the output of: ${BINARY} hash-password
     Then test both files: cd ${APP_DIR} && SSM_CONFIG=${CONFIG_PATH} ${BINARY} check
  2. Confirm this user can write the Caddyfile, web_root and backup_dir (set up above where possible).
  3. Allow passwordless sudo for only: systemctl start|stop|reload caddy
     and for validating the Caddyfile as ${caddy_user}, with this sudoers line:
       $(id -un) ALL=(${caddy_user}) NOPASSWD: ${caddy_binary} validate --config ${caddyfile} --adapter caddyfile
     To build sites from their repositories (optional), also add:
       $(id -un) ALL=(root) NOPASSWD: ${systemctl_binary} start ${BUILD_UNIT_NAME}, ${systemctl_binary} stop ${BUILD_UNIT_NAME}
     (add a file under /etc/sudoers.d/ using visudo -f).
  4. ${service_step}
  5. Make the dashboard reachable over Tailscale only:
       sudo tailscale serve --bg --https=8443 http://${host}:${port}
     Don't use "tailscale funnel" or a public Caddy site for it. See "Access over
     Tailscale" in README.md.
EOF
