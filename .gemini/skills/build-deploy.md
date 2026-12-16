# Skill: Build Binaries and Docker Images

This skill outlines how to build component binaries, build local Docker images, and submit images for cloud builds.

## Purpose
Use this skill when you need to compile components (such as operator, config-reloader, thanos) or build container images for deployment.

## Execution Options

### Option 1: Build All Component Binaries Locally
Compiles all Go binaries natively:
```bash
NO_DOCKER=1 make bin
```
* **Compiles components**: `config-reloader`, `operator`, `go-synthetic`, `frontend` (`thanos` is container-only and built via `make thanos`).
* **Output directory**: Binaries are written to `./build/bin/`.
* **Crypto settings**: Built with `CGO_ENABLED=0 GOFIPS140=latest`, so FIPS 140-3 mode is on by default as in the images, using the Go Cryptographic Module of the local toolchain. Only the Docker builds use the pinned module version (`GOFIPS140=v1.26.0-cd900eea`).

### Option 2: Build a Single Binary Locally
To build a specific component (e.g. `operator`):
```bash
NO_DOCKER=1 make operator
```

### Option 3: Build Docker Image Locally (default)
Builds the docker container image for a component locally using Docker:
```bash
make operator
```
* **Tag format**: Locally tagged as `gmp/<binary_name>` (e.g. `gmp/operator`).
* **Build gate**: The `Dockerfile` runs `hack/verify-fips-binary.sh` on the binary, so the build fails unless the binary is static, built without cgo, and built against the pinned Go Cryptographic Module with FIPS 140-3 mode on by default.

### Option 4: Build and Push Docker Image to Registry
Builds, tags, and pushes the image to a custom container registry:
```bash
DOCKER_PUSH=1 IMAGE_REGISTRY=<your_registry> TAG_NAME=<your_tag> make operator
```
* **Output**: Pushes image to `<IMAGE_REGISTRY>/operator:<TAG_NAME>`.
* **Automatic Manifest Update**: Automatically updates image references in `manifests/` and `examples/`.

### Option 5: Build Multi-Arch Images using Google Cloud Build
Submits a build job to Google Cloud Build:
```bash
CLOUD_BUILD=1 IMAGE_REGISTRY=<your_registry> TAG_NAME=<your_tag> make operator
```
* **Prerequisites**: Requires `gcloud` installed, authenticated, and a GCP project set as active.

### Option 6: Build the Release Images for All Platforms
Builds every release image for `linux/arm64` and `linux/amd64` into OCI archives, as the release pipeline does:
```bash
./hack/build-release-images.sh
```
* **No emulation**: The builder stages cross-compile and the final stages only copy files, so no emulator (QEMU) is needed. `REQUIRE_NO_EMULATION=1` makes the script fail if the builder has one, which is how CI proves it.
* **Single image**: Pass image names to build a subset, e.g. `./hack/build-release-images.sh operator`.

## Verification
- For local binaries: check that the file exists under `./build/bin/<name>` and is executable.
- For Docker builds: run `./hack/verify-fips-images.sh` to audit the images built by `make bin`, or pass image references (e.g. `./hack/verify-fips-images.sh gmp/operator`). It checks the build settings of the binary, that the image has no C library, that the binary starts, and that a service logs `FIPS 140-3 mode is enabled` and refuses to start with `GODEBUG=fips140=off`.
