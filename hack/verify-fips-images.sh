#!/usr/bin/env bash

# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Audits container images of this repository's Go binaries. For each image:
#
#   1. The binary passes hack/verify-fips-binary.sh.
#   2. The image contains no C library and no dynamic loader.
#   3. The binary starts: it exits 0 when run with --help.
#   4. A service logs at startup that FIPS 140-3 mode is enabled, together with
#      the version of the Go Cryptographic Module that it was built against.
#   5. A service refuses to start when GODEBUG=fips140=off turns the mode off.
#
# Checks 3 to 5 run the image without network access. They are skipped, with a
# note, for an image of another platform than the Docker host.
#
# Usage: hack/verify-fips-images.sh [image...]
# Env:   RUN_TIMEOUT  seconds to wait for a container (default 60).
#
# Without arguments, the script audits the images that `make bin` builds
# (gmp/<name>). Arguments are local tags or registry references.

set -o errexit
set -o nounset
set -o pipefail

REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." &>/dev/null && pwd)
readonly REPO_ROOT

# Binaries that do not call secutil.CheckFIPS140 at startup, so checks 4 and 5
# do not apply to them (CLI tools and the unmodified upstream thanos binary).
# Every other binary has to pass them: a new binary either calls
# secutil.CheckFIPS140 or is listed here deliberately.
readonly NO_STARTUP_CHECK=(gmp-migrate go-synthetic thanos)

# Log messages of the startup check, defined in pkg/secutil/fips140.go.
readonly ENABLED_MSG="FIPS 140-3 mode is enabled"
readonly REFUSED_MSG="Refusing to start"

readonly RUN_TIMEOUT=${RUN_TIMEOUT:-60}

for tool in docker go readelf tar; do
	if ! command -v "${tool}" >/dev/null; then
		echo "$(basename "$0"): required tool not found: ${tool}" >&2
		exit 2
	fi
done

WORK=$(mktemp -d)
readonly WORK
# The container that is currently in use, removed on exit if the script stops early.
container=""
cleanup() {
	if [[ -n "${container}" ]]; then
		docker rm --force "${container}" >/dev/null 2>&1 || true
	fi
	rm -rf "${WORK}"
}
trap cleanup EXIT

HOST_PLATFORM=$(docker version --format '{{.Server.Os}}/{{.Server.Arch}}')
readonly HOST_PLATFORM

# Result of the image that is being audited.
image_ok=true

pass() {
	echo "  OK:   $*"
}

fail() {
	image_ok=false
	echo "  FAIL: $*" >&2
}

# run_image runs a container with the given `docker run` arguments and waits
# until it exits, until its output contains the first argument (if not empty),
# or until RUN_TIMEOUT seconds have passed. It leaves the output in
# ${WORK}/run.log and the exit code in run_exit, which is empty if the
# container was still running. If the container cannot be created or started,
# for example because its binary is not executable, run_error says so and
# ${WORK}/run.log holds the error.
run_exit=""
run_error=""
run_image() {
	local until_log=$1
	shift
	local deadline=$((SECONDS + RUN_TIMEOUT))
	local running

	run_exit=""
	run_error=""
	if ! container=$(docker create --network none "$@" 2>"${WORK}/run.log"); then
		container=""
		run_error="the container cannot be created"
		return
	fi
	if ! docker start "${container}" >/dev/null 2>"${WORK}/run.log"; then
		docker rm --force "${container}" >/dev/null
		container=""
		run_error="the container cannot be started"
		return
	fi
	while ((SECONDS < deadline)); do
		docker logs "${container}" >"${WORK}/run.log" 2>&1
		running=$(docker inspect --format '{{.State.Running}}' "${container}")
		if [[ "${running}" != "true" ]]; then
			break
		fi
		if [[ -n "${until_log}" ]] && grep -qF -- "${until_log}" "${WORK}/run.log"; then
			break
		fi
		sleep 0.5
	done
	running=$(docker inspect --format '{{.State.Running}}' "${container}")
	if [[ "${running}" != "true" ]]; then
		run_exit=$(docker inspect --format '{{.State.ExitCode}}' "${container}")
	fi
	docker logs "${container}" >"${WORK}/run.log" 2>&1
	docker rm --force "${container}" >/dev/null
	container=""
}

# run_result describes how the last run_image ended.
run_result() {
	if [[ -n "${run_error}" ]]; then
		echo "${run_error}"
	elif [[ -n "${run_exit}" ]]; then
		echo "exit code ${run_exit}"
	else
		echo "still running after ${RUN_TIMEOUT}s"
	fi
}

audit_image() {
	local image=$1
	local entrypoint platform name module_version exempt

	image_ok=true
	echo ">> ${image}"
	if ! docker image inspect "${image}" >/dev/null 2>&1 && ! docker pull --quiet "${image}" >/dev/null; then
		fail "the image is neither available locally nor can it be pulled"
		return
	fi
	platform=$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "${image}")
	entrypoint=$(docker image inspect --format '{{with .Config.Entrypoint}}{{index . 0}}{{end}}' "${image}")
	if [[ -z "${entrypoint}" ]]; then
		fail "the image has no entrypoint"
		return
	fi
	name=$(basename "${entrypoint}")

	# Checks 1 and 2 read the files of the image without running it.
	container=$(docker create "${image}")
	if ! docker cp --follow-link "${container}:${entrypoint}" "${WORK}/${name}" >/dev/null 2>"${WORK}/cp.log"; then
		docker rm --force "${container}" >/dev/null
		container=""
		fail "the entrypoint ${entrypoint} cannot be copied out of the image:"
		sed 's#^#        #' "${WORK}/cp.log" >&2
		return
	fi
	docker export "${container}" | tar -t >"${WORK}/files"
	docker rm --force "${container}" >/dev/null
	container=""

	if "${REPO_ROOT}/hack/verify-fips-binary.sh" "${WORK}/${name}" >"${WORK}/binary.log" 2>&1; then
		pass "$(sed "s#^OK *${WORK}/##" "${WORK}/binary.log")"
	else
		fail "${entrypoint} (${platform}) does not pass hack/verify-fips-binary.sh:"
		sed "s#${WORK}/##; s#^#        #" "${WORK}/binary.log" >&2
	fi

	if grep -E '(^|/)(libc\.so[^/]*|libc-[0-9.]+\.so|ld-linux[^/]*|ld-musl[^/]*)$' "${WORK}/files" >"${WORK}/libc"; then
		fail "the image contains a C library or a dynamic loader: $(tr '\n' ' ' <"${WORK}/libc")"
	else
		pass "no C library or dynamic loader among the $(wc -l <"${WORK}/files" | tr -d ' ') files of the image"
	fi

	if [[ "${platform}" != "${HOST_PLATFORM}" ]]; then
		echo "  SKIP: checks that run the image: it is ${platform}, the Docker host is ${HOST_PLATFORM}"
		return
	fi

	run_image "" "${image}" --help
	if [[ "${run_exit}" == "0" ]]; then
		pass "${name} --help exits 0 on ${platform}"
	else
		fail "${name} --help did not exit 0 ($(run_result))"
		sed 's#^#        #' "${WORK}/run.log" >&2
		if [[ -n "${run_error}" ]]; then
			# The remaining checks need a container that starts.
			return
		fi
	fi

	for exempt in "${NO_STARTUP_CHECK[@]}"; do
		if [[ "${name}" == "${exempt}" ]]; then
			echo "  SKIP: startup check: ${name} is in NO_STARTUP_CHECK"
			return
		fi
	done

	# The version comes from the binary, which check 1 compared with the pinned
	# one, so the running process has to report that same version. It reports
	# crypto/fips140.Version, which leaves out the suffix that tells copies of
	# one module version apart (v1.26.0-cd900eea is reported as v1.26.0).
	module_version=$(go version -m "${WORK}/${name}" 2>/dev/null | sed -n $'s/^\tbuild\tGOFIPS140=//p' || true)
	module_version=${module_version%%-*}
	run_image "${ENABLED_MSG}" "${image}"
	grep -F -- "${ENABLED_MSG}" "${WORK}/run.log" >"${WORK}/enabled.log" || true
	if [[ -n "${module_version}" ]] && grep -qF -- "${module_version}" "${WORK}/enabled.log"; then
		pass "${name} logs \"${ENABLED_MSG}\" with module version ${module_version}"
	else
		fail "${name} did not log \"${ENABLED_MSG}\" with module version ${module_version:-(unknown)} at startup"
		sed 's#^#        #' "${WORK}/run.log" >&2
	fi

	run_image "" --env GODEBUG=fips140=off "${image}"
	if [[ "${run_exit}" == "1" ]] && grep -qF -- "${REFUSED_MSG}" "${WORK}/run.log"; then
		pass "${name} refuses to start with GODEBUG=fips140=off"
	else
		fail "${name} did not refuse to start with GODEBUG=fips140=off ($(run_result))"
		sed 's#^#        #' "${WORK}/run.log" >&2
	fi
}

images=("$@")
if ((${#images[@]} == 0)); then
	# The same images as `make bin` builds.
	for df in "${REPO_ROOT}"/cmd/*/Dockerfile "${REPO_ROOT}"/examples/instrumentation/*/Dockerfile; do
		images+=("gmp/$(basename "$(dirname "${df}")")")
	done
fi

failed=()
for image in "${images[@]}"; do
	audit_image "${image}"
	if [[ "${image_ok}" != "true" ]]; then
		failed+=("${image}")
	fi
done

if ((${#failed[@]} > 0)); then
	echo "FAILED: ${#failed[@]} of ${#images[@]} images: ${failed[*]}" >&2
	exit 1
fi
echo "All ${#images[@]} images verified"
