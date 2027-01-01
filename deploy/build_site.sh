#!/usr/bin/env bash
# Builds one site inside the sandbox of falcon-ssm-build.service. Falcon-SSM
# copies this script into the job folder together with:
#   source.tar      the repository's files
#   command.sh      the build command from sites.ini
#   output_folder   the folder to publish
# It writes output.tar and build.log, which already exist. Everything else it
# creates is temporary.
set -euo pipefail

MAX_LOG_BYTES=262144
job_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
build_dir="$(mktemp -d)"
trap 'rm -rf "${build_dir}"' EXIT
export HOME="${build_dir}/home"
export BUNDLE_PATH="${build_dir}/bundle"

build_site() {
    mkdir "${HOME}" "${build_dir}/site"
    tar -xf "${job_dir}/source.tar" -C "${build_dir}/site"
    cd "${build_dir}/site"
    if [[ -f Gemfile ]]; then
        echo "Installing gems from Gemfile"
        bundle install --quiet
    fi
    if [[ -f requirements.txt ]]; then
        echo "Installing Python packages from requirements.txt"
        python3 -m venv "${build_dir}/venv"
        # shellcheck disable=SC1091
        source "${build_dir}/venv/bin/activate"
        pip install --quiet --disable-pip-version-check -r requirements.txt
    fi
    bash -eo pipefail "${job_dir}/command.sh"
    tar -cf "${job_dir}/output.tar" -C "${build_dir}/site/$(<"${job_dir}/output_folder")" .
}

# Keep the start of a long log, and keep reading so the build is not cut off.
build_site 2>&1 </dev/null | { head -c "${MAX_LOG_BYTES}"; cat >/dev/null; } >"${job_dir}/build.log"
