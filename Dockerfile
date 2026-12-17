# Setup defaults for build arguments
ARG BASE_IMAGE=registry.access.redhat.com/ubi8/ubi-minimal
ARG BASE_IMAGE_VERSION=8.10-1797496006
ARG GO_VERSION=1.27.2
ARG BUILDER_IMAGE=golang:${GO_VERSION}
ARG GOTOOLCHAIN=auto
ARG BUILDPLATFORM
# GOFIPS140 pins the Go 1.24+ native FIPS 140-3 Cryptographic Module version
# linked into the manager binary. Pinning to the frozen, submitted-for-validation
# module (v1.0.0) keeps the build traceable; this also defaults fips140 mode to on.
ARG GOFIPS140=v1.0.0

# Build the manager binary
FROM --platform=${BUILDPLATFORM} ${BUILDER_IMAGE} AS builder

WORKDIR /workspace
ENV GOTOOLCHAIN=${GOTOOLCHAIN}

# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# Buildx arm64 has hit Go toolchain crashes under QEMU emulation. Keep the
# builder on the native build platform and cross-compile the target binary.
RUN go mod download

# Copy the go source
COPY cmd/main.go cmd/main.go
COPY api/ api/
COPY internal/controller/ internal/controller/
COPY pkg/ pkg/
COPY tools/ tools/
COPY hack hack/

# Build
# TARGETOS and TARGETARCH are provided by buildx via the --platform flag, but
# they must be declared with ARG in this stage to be visible inside the RUN.
# Without these declarations GOARCH expands to empty and Go falls back to the
# builder's native arch, producing a binary that mismatches the image manifest.
ARG TARGETOS
ARG TARGETARCH
# GOFIPS140 (defaulted to v1.0.0 above) links the CMVP-certified (Certificate
# #5247) Go Cryptographic Module into the binary and enables FIPS 140-3 mode by
# default. See https://go.dev/doc/security/fips140.
ARG GOFIPS140
RUN CGO_ENABLED=0 GOOS="${TARGETOS:-linux}" GOARCH="${TARGETARCH}" GOFIPS140="${GOFIPS140}" go build -a -o manager cmd/main.go

# Use BASE_IMAGE as the base image
FROM ${BASE_IMAGE}:${BASE_IMAGE_VERSION}

ENV OPERATOR=/manager \
    USER_UID=1001 \
    USER_NAME=nonroot

# Install necessary packages and configure user
RUN if grep -q 'Ubuntu' /etc/os-release; then \
        apt-get update && \
        apt-get install -y --no-install-recommends passwd && \
        apt-get install -y --no-install-recommends krb5-locales && \
        apt-get install -y --no-install-recommends unattended-upgrades && \
        useradd -ms /bin/bash nonroot -u 1001 && \
        apt-get install -y --no-install-recommends ca-certificates && \
        update-ca-certificates && \
        unattended-upgrades -v && \
        apt-get clean && rm -rf /var/lib/apt/lists/*; \
    elif grep -q 'Amazon Linux' /etc/os-release; then \
        yum -y install shadow-utils && \
        useradd -ms /bin/bash nonroot -u 1001 && \
        yum install -y ca-certificates && \
        update-ca-trust &&  \
        yum update -y krb5-libs && yum clean all && \
        yum -y update-minimal --security --sec-severity=Important --sec-severity=Critical && \
        yum -y update-minimal --security --sec-severity=Moderate && \
        yum -y update-minimal --security --sec-severity=Low; \
    else \
        microdnf -y install shadow-utils && \
        useradd -ms /bin/bash nonroot -u 1001 && \
        microdnf install -y ca-certificates && \
        update-ca-trust &&  \
        microdnf update -y krb5-libs && \
        microdnf update -y libstdc++ && \
        microdnf update -y libxml2 && \
        microdnf update -y libgcc && \
        microdnf update -y gnutls && \
        microdnf update -y json-glib && \
        microdnf clean all; \
    fi

# Metadata
LABEL name="splunk" \
      maintainer="support@splunk.com" \
      vendor="splunk" \
      version="3.2.0" \
      release="1" \
      summary="Simplify the Deployment & Management of Splunk Products on Kubernetes" \
      description="The Splunk Operator for Kubernetes (SOK) makes it easy for Splunk Administrators to deploy and operate Enterprise deployments in a Kubernetes infrastructure. Packaged as a container, it uses the operator pattern to manage Splunk-specific custom resources, following best practices to manage all the underlying Kubernetes objects for you."

# Set up workspace
WORKDIR /
RUN mkdir /licenses && \
    mkdir -p /tools/k8_probes

# Copy necessary files from the builder stage and other resources
COPY --from=builder /workspace/manager .
COPY tools/EULA_Red_Hat_Universal_Base_Image_English_20190422.pdf /licenses
COPY LICENSE /licenses/LICENSE-2.0.txt
COPY tools/k8_probes/livenessProbe.sh /tools/k8_probes/
COPY tools/k8_probes/readinessProbe.sh /tools/k8_probes/
COPY tools/k8_probes/startupProbe.sh /tools/k8_probes/

# Set the user
USER 1001

# Start the manager
ENTRYPOINT ["/manager"]
