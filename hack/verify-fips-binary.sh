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

# Verifies how Go binaries were built. Each binary must:
#
#   - be built against the pinned version of the Go Cryptographic Module
#     (GOFIPS140), and never against an alias such as "latest" or "certified",
#   - have FIPS 140-3 mode on by default (fips140=on in its default GODEBUG),
#   - be built without cgo and without GOEXPERIMENT=boringcrypto,
#   - be statically linked.
#
# The Dockerfiles run this script on the binary they just built, so an image
# cannot be built from a binary that fails it. It only reads the build
# information and the ELF headers, so it works on cross-compiled binaries.
#
# Usage: verify-fips-binary.sh <binary>...
#        verify-fips-binary.sh --print-expected-gofips140
#
# The second form verifies nothing: it prints the version that binaries must
# be built against, for tools that have to build or test with the same one.

set -o errexit
set -o nounset
set -o pipefail

# The version of the Go Cryptographic Module that binaries must be built
# against, with the suffix that names the sealed copy. It is deliberately not
# configurable: changing the module means changing this line together with
# GOFIPS140 in the Dockerfiles. A Go release can seal the same version again
# under a new suffix, so both can also have to change with the builder image.
readonly EXPECTED_GOFIPS140="v1.26.0-cd900eea"

if (($# == 1)) && [[ "$1" == "--print-expected-gofips140" ]]; then
	echo "${EXPECTED_GOFIPS140}"
	exit 0
fi

if (($# == 0)) || [[ "$1" == -* ]]; then
	echo "usage: $(basename "$0") <binary>..." >&2
	echo "       $(basename "$0") --print-expected-gofips140" >&2
	exit 2
fi

for tool in go readelf; do
	if ! command -v "${tool}" >/dev/null; then
		echo "$(basename "$0"): required tool not found: ${tool}" >&2
		exit 2
	fi
done

rc=0
for bin in "$@"; do
	errs=()

	go_version=""
	if ! info=$(go version -m "${bin}" 2>&1); then
		errs+=("cannot read Go build information: ${info}")
	else
		# The first line is "<path>: go1.X.Y", followed by " X:<experiments>" if
		# the toolchain was built or run with non-default experiments.
		go_version=${info%%$'\n'*}
		go_version=${go_version##*: }
		if grep -qE 'X:([a-z0-9]+,)*boringcrypto' <<<"${go_version}"; then
			errs+=("built with GOEXPERIMENT=boringcrypto")
		fi
		if grep -qE $'^\tbuild\tGOEXPERIMENT=(.*,)?boringcrypto(,.*)?$' <<<"${info}"; then
			errs+=("GOEXPERIMENT enables boringcrypto")
		fi
		if ! grep -qxF $'\tbuild\tGOFIPS140='"${EXPECTED_GOFIPS140}" <<<"${info}"; then
			errs+=("GOFIPS140 is not ${EXPECTED_GOFIPS140} (got: $(grep -oE 'GOFIPS140=.*' <<<"${info}" || echo "GOFIPS140 unset"))")
		fi
		if ! grep -qE $'^\tbuild\tDefaultGODEBUG=(.*,)?fips140=on(,.*)?$' <<<"${info}"; then
			errs+=("default GODEBUG does not contain fips140=on")
		fi
		if ! grep -qxF $'\tbuild\tCGO_ENABLED=0' <<<"${info}"; then
			errs+=("CGO_ENABLED is not 0")
		fi
	fi

	# A statically linked executable has neither an interpreter nor a dynamic
	# section. Require a loadable segment too, so that unexpected readelf output
	# is not mistaken for a pass.
	if ! segments=$(readelf --program-headers --wide "${bin}" 2>&1); then
		errs+=("cannot read ELF program headers: ${segments}")
	elif ! grep -qE '^[[:space:]]*LOAD[[:space:]]' <<<"${segments}"; then
		errs+=("no loadable segment found in the ELF program headers")
	elif grep -qE '^[[:space:]]*(INTERP|DYNAMIC)[[:space:]]' <<<"${segments}"; then
		errs+=("not statically linked (interpreter or dynamic section present)")
	fi

	if ((${#errs[@]} > 0)); then
		rc=1
		echo "FAIL ${bin}:" >&2
		printf '  - %s\n' "${errs[@]}" >&2
	else
		echo "OK   ${bin}: ${go_version} GOFIPS140=${EXPECTED_GOFIPS140} fips140=on CGO_ENABLED=0 static"
	fi
done
exit "${rc}"
