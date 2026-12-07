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

# Builds the release images the way the release pipeline builds them: one
# `docker buildx build` per image for linux/arm64 and linux/amd64 together,
# written to an OCI archive, on a docker-container builder, without setting up
# an emulator.
#
# No Dockerfile runs a step on the target platform: the builder stages run on
# the build platform and cross-compile, and the final stages only copy files.
# A multi-platform build therefore needs no emulation, and this script fails
# if that stops being true. Each Dockerfile runs hack/verify-fips-binary.sh on
# its binary once per platform, so a successful run means that every binary of
# every platform passed it.
#
# Usage: hack/build-release-images.sh [image...]
# Env:   OUT_DIR               directory for the OCI archives (default: a new
#                              temporary directory).
#        BUILDER               buildx builder to use, created if it does not
#                              exist (default gmp-release-build). Remove it with
#                              `docker buildx rm <name>`.
#        REQUIRE_NO_EMULATION  set to 1 to fail if the builder can run binaries
#                              of another architecture, so that a successful
#                              run proves that the builds need no emulation.
#
# Without arguments, all release images are built.

set -o errexit
set -o nounset
set -o pipefail

REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." &>/dev/null && pwd)
readonly REPO_ROOT

# Image name and Dockerfile of each release image.
readonly IMAGES=(
	"config-reloader:cmd/config-reloader/Dockerfile"
	"rule-evaluator:cmd/rule-evaluator/Dockerfile"
	"operator:cmd/operator/Dockerfile"
	"frontend:cmd/frontend/Dockerfile"
	"example-app:examples/instrumentation/go-synthetic/Dockerfile"
	"datasource-syncer:cmd/datasource-syncer/Dockerfile"
)
readonly PLATFORMS="linux/arm64,linux/amd64"
readonly BUILDER=${BUILDER:-gmp-release-build}

# Reject unknown image names before anything is created or built.
names=()
for entry in "${IMAGES[@]}"; do
	names+=("${entry%%:*}")
done
unknown=()
for arg in "$@"; do
	known=false
	for name in "${names[@]}"; do
		if [[ "${arg}" == "${name}" ]]; then
			known=true
		fi
	done
	if [[ "${known}" != "true" ]]; then
		unknown+=("${arg}")
	fi
done
if ((${#unknown[@]} > 0)); then
	echo "Unknown release image: ${unknown[*]}" >&2
	echo "Release images: ${names[*]}" >&2
	exit 2
fi

OUT_DIR=${OUT_DIR:-$(mktemp -d)}
readonly OUT_DIR
mkdir -p "${OUT_DIR}"

if ! docker buildx inspect "${BUILDER}" >/dev/null 2>&1; then
	echo ">> creating buildx builder ${BUILDER}"
	docker buildx create --name "${BUILDER}" --driver docker-container >/dev/null
fi

# A builder lists the platforms it can run binaries for. Without an emulator
# that is the architecture of the host only. A platform that was set when the
# builder was created is marked with "*", and a platform can have a variant,
# such as linux/arm64/v8.
builder_platforms=$(docker buildx inspect --bootstrap "${BUILDER}" | sed -n 's/^Platforms: *//p')
host_arch=$(docker version --format '{{.Server.Arch}}')
foreign=()
for platform in ${PLATFORMS//,/ }; do
	arch=${platform#linux/}
	if [[ "${arch}" != "${host_arch}" ]] && grep -qE "(^|[ ,])${platform}(/|\*|,|\$)" <<<"${builder_platforms}"; then
		foreign+=("${platform}")
	fi
done
echo ">> builder ${BUILDER} on ${host_arch} runs: ${builder_platforms:-(unknown)}"
# Why this run does not show that the image builds need no emulation, if so.
unproven=""
if [[ -z "${builder_platforms}" ]]; then
	unproven="docker buildx inspect does not list the platforms of the builder"
elif ((${#foreign[@]} > 0)); then
	unproven="the builder lists ${foreign[*]} among the platforms it can run"
fi
if [[ -n "${unproven}" ]]; then
	if [[ "${REQUIRE_NO_EMULATION:-}" == "1" ]]; then
		echo "REQUIRE_NO_EMULATION=1, but ${unproven}, so this run cannot show that the image builds need no emulation." >&2
		exit 1
	fi
	echo ">> note: ${unproven}; this run does not show that the image builds need no emulation"
fi

built=()
for entry in "${IMAGES[@]}"; do
	name=${entry%%:*}
	dockerfile=${entry#*:}
	if (($# > 0)) && [[ " $* " != *" ${name} "* ]]; then
		continue
	fi
	echo ">> building ${name} for ${PLATFORMS}"
	docker buildx build \
		--builder "${BUILDER}" \
		--platform "${PLATFORMS}" \
		--output "type=oci,dest=${OUT_DIR}/${name}.tar" \
		--provenance=false \
		--sbom=false \
		-f "${REPO_ROOT}/${dockerfile}" \
		"${REPO_ROOT}"
	built+=("${name}")
done

echo "Built ${#built[@]} release images for ${PLATFORMS} in ${OUT_DIR}: ${built[*]}"
