# Copyright 2024 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

FROM --platform=$BUILDPLATFORM google-go.pkg.dev/golang:1.27.5@sha256:414663329f3acb5422b044193e8075255a0b39f6881aab9091c13568268badaf AS buildbase
WORKDIR /app
COPY go.mod go.sum ./
COPY hack/retry.sh hack/retry.sh
# Copy the Go vendor directory only if it exists. Vendor folder will automatically
# cause 'go build' to use -mod=vendor flag (otherwise -mod=mod is used).
COPY vendor* vendor
ENV GOMODCACHE=/gocache/mod
ENV GOCACHE=/gocache/build
ENV GOTOOLCHAIN=local
# Pre-download Go modules with retries before anything else is copied, so this
# layer is keyed on go.mod/go.sum only and is shared by every image build.
# proxy.golang.org occasionally resets streams mid-download and `go build` does
# not retry, which is the most common cause of flaky CI image builds. The build
# step then runs with GOPROXY=off so it fails loudly instead of using the network.
# The module cache deliberately lives in this layer rather than in a cache mount:
# BuildKit may garbage-collect cache mounts between `docker build` invocations
# (observed on GitHub runners), whereas an evicted layer is simply rebuilt.
# When vendor/ is populated, go build uses it and needs no module cache.
RUN if [ ! -d vendor ]; then ./hack/retry.sh go mod download; fi
# Install yq (used to read the version below) as a native host binary, before any
# target OS/arch is configured, so cross-arch builds do not try to cgo-compile it.
COPY tools tools
RUN --mount=type=cache,target=/gocache/build \
	CGO_ENABLED=0 GOBIN=/usr/local/bin ./hack/retry.sh go -C tools install github.com/mikefarah/yq/v4
COPY charts/values.global.yaml charts/values.global.yaml
COPY hack/verify-fips-binary.sh hack/verify-fips-binary.sh
ARG TARGETOS
ARG TARGETARCH
# Build against a pinned, frozen version of the Go Cryptographic Module, in pure
# Go. GOFIPS140 also makes fips140=on the default GODEBUG of the binary, so FIPS
# 140-3 mode is on at run time without runtime configuration. The builder image
# defaults to GOEXPERIMENT=boringcrypto, which cannot be combined with GOFIPS140.
# The suffix of the version names one sealed copy of the module: without it, the
# toolchain chooses the copy. hack/verify-fips-binary.sh checks the result: keep
# the version in sync with it.
ENV GOEXPERIMENT=noboringcrypto
ENV CGO_ENABLED=0
ENV GOFIPS140=v1.26.0-cd900eea
ENV GOOS=${TARGETOS}
ENV GOARCH=${TARGETARCH}
COPY cmd/config-reloader cmd/config-reloader
COPY internal internal
COPY pkg/secutil pkg/secutil
RUN --mount=type=cache,target=/gocache/build \
	export GOPROXY=off && \
	GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
	go build \
	-ldflags="-X github.com/prometheus/common/version.Version=$(yq '.version' charts/values.global.yaml) \
	-X github.com/prometheus/common/version.BuildDate=$(date --iso-8601=seconds)" \
	-o config-reloader \
	./cmd/config-reloader && \
	./hack/verify-fips-binary.sh config-reloader


FROM gke.gcr.io/gke-distroless/static:gke_distroless_20261124.00_p0@sha256:ec32f3df8c80131364c4fa4283c608c4205b456a5824ffe237d06b502d8b8c21
COPY --from=buildbase /app/config-reloader /bin/config-reloader
ENTRYPOINT ["/bin/config-reloader"]
