#!/usr/bin/env bash
# Checks on a host that the site build sandbox really isolates builds.
# Run as the service user, after first_time_install.sh and the sudoers setup:
#   ./deploy/check_sandbox.sh
# It starts falcon-ssm-build.service with a harmless test job and changes no site.
set -euo pipefail

UNIT_NAME="falcon-ssm-build.service"
UNIT_FILE="${UNIT_FILE:-/etc/systemd/system/${UNIT_NAME}}"
CADDY_ADMIN_PORT=2019
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

[[ -r "${UNIT_FILE}" ]] || die "${UNIT_FILE} not found; run first_time_install.sh"
job_dir="$(sed -n 's/^BindPaths=\(.*\):.*/\1/p' "${UNIT_FILE}")"
read -r app_dir caddyfile <<<"$(sed -n 's/^InaccessiblePaths=-\([^ ]*\) -\([^ ]*\)$/\1 \2/p' "${UNIT_FILE}")"
[[ -n "${job_dir}" && -n "${app_dir}" && -n "${caddyfile}" ]] || die "could not read the paths in ${UNIT_FILE}"
mkdir "${job_dir}" || die "could not create ${job_dir}; is a deployment running?"
trap 'rm -rf "${job_dir}"' EXIT

mkdir "${job_dir}/empty"
tar -cf "${job_dir}/source.tar" -C "${job_dir}/empty" .
cp "${script_dir}/build_site.sh" "${job_dir}/"
echo . > "${job_dir}/output_folder"
touch "${job_dir}/output.tar" "${job_dir}/build.log"
cat > "${job_dir}/command.sh" <<PROBE
blocked() { if "\${@:2}" >/dev/null 2>&1; then echo "FAIL  \$1"; else echo "ok    \$1"; fi; }
allowed() { if "\${@:2}" >/dev/null 2>&1; then echo "ok    \$1"; else echo "FAIL  \$1"; fi; }
connect() { timeout 5 bash -c "exec 3<>/dev/tcp/\$1/\$2"; }
blocked "build user is not the service user" test "\$(id -u)" = "$(id -u)"
blocked "cannot read the app folder and .env" ls "${app_dir}"
blocked "cannot read the Caddyfile" head -c 1 "${caddyfile}"
blocked "cannot read the service user's home" ls "${HOME}"
blocked "cannot use sudo" sudo -n true
blocked "cannot write to /etc" touch /etc/falcon-ssm-check
blocked "cannot change the job" touch "\$(dirname "\${BASH_SOURCE[0]}")/new-file"
blocked "cannot reach Caddy's admin API" connect 127.0.0.1 ${CADDY_ADMIN_PORT}
allowed "can download packages" connect pypi.org 443
PROBE
chmod 755 "${job_dir}"
chmod 644 "${job_dir}"/*.sh "${job_dir}/source.tar" "${job_dir}/output_folder"
chmod 666 "${job_dir}/output.tar" "${job_dir}/build.log"

if ! (exec 3<>"/dev/tcp/127.0.0.1/${CADDY_ADMIN_PORT}") 2>/dev/null; then
    echo "Note: Caddy's admin API is not running, so its check proves nothing."
fi
sudo -n systemctl start "${UNIT_NAME}" || { cat "${job_dir}/build.log"; die "the build unit failed; see: journalctl -u ${UNIT_NAME}"; }
cat "${job_dir}/build.log"
[[ "$(grep -c '^ok ' "${job_dir}/build.log")" -eq 9 ]] || die "the sandbox does not isolate builds; don't use build commands on this host"
echo "The sandbox works."
