# Copyright 2026 Google LLC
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

# Pin upstream Thanos main commit containing stateless Ruler RW2, GCP IAM query
# auth, alert restoration, Cloud Console generatorURL templating, and st-storage.
ARG THANOS_COMMIT=16ee3f8805b507cb516816a65bae8cc017211e35
ARG THANOS_TARBALL_SHA256=8f5df8b0aa77fac44b2e291e2bac4c2f0a7dd78b485668cbb9b189614ebc951a

COPY hack/retry.sh hack/retry.sh
COPY hack/verify-fips-binary.sh hack/verify-fips-binary.sh
ENV GOMODCACHE=/gocache/mod
ENV GOCACHE=/gocache/build
ENV GOTOOLCHAIN=local

# Fetch and verify the pinned Thanos source archive, then pre-download its Go
# modules into an image layer (not a cache mount) so go build runs offline.
RUN ./hack/retry.sh wget -qO /tmp/thanos.tar.gz \
	"https://github.com/thanos-io/thanos/archive/${THANOS_COMMIT}.tar.gz" && \
	echo "${THANOS_TARBALL_SHA256}  /tmp/thanos.tar.gz" | sha256sum -c - && \
	mkdir -p /src/thanos && \
	tar -xzf /tmp/thanos.tar.gz --strip-components=1 -C /src/thanos && \
	rm -f /tmp/thanos.tar.gz && \
	cd /src/thanos && \
	/app/hack/retry.sh go mod download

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

RUN --mount=type=cache,target=/gocache/build \
	export GOPROXY=off && \
	cd /src/thanos && \
	GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
	go build \
	-tags "netgo,slicelabels" \
	-ldflags="-X github.com/prometheus/common/version.Version=${THANOS_COMMIT} \
	-X github.com/prometheus/common/version.Revision=${THANOS_COMMIT} \
	-X github.com/prometheus/common/version.Branch=main \
	-X github.com/prometheus/common/version.BuildDate=$(date --iso-8601=seconds)" \
	-o /app/thanos \
	./cmd/thanos && \
	/app/hack/verify-fips-binary.sh /app/thanos

FROM gke.gcr.io/gke-distroless/static:gke_distroless_20261124.00_p0@sha256:ec32f3df8c80131364c4fa4283c608c4205b456a5824ffe237d06b502d8b8c21
COPY --from=buildbase /app/thanos /bin/thanos
ENTRYPOINT ["/bin/thanos"]
