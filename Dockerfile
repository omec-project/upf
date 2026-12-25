# SPDX-License-Identifier: Apache-2.0
# Copyright 2020-present Open Networking Foundation
# Copyright 2019-present Intel Corporation

# Stage builder: install BESS build dependencies from the imported source tree
FROM ubuntu:26.04@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd AS builder

ENV DEBIAN_FRONTEND=noninteractive

COPY bess/env/ansible.cfg /tmp/
COPY bess/env/build-dep.yml /tmp/
COPY bess/env/kmod.yml /tmp/
COPY bess/env/ci.yml /tmp/
COPY bess/env/requirements-dev.txt /tmp/

RUN apt-get update && \
    apt-get install -y \
    --no-install-recommends \
    ansible \
    curl && \
    ANSIBLE_CONFIG=/tmp/ansible.cfg ansible-playbook /tmp/ci.yml -i "localhost," -c local && \
    apt-get clean && \
    rm -rf /var/lib/apt/lists/*

# Stage bess-build: build BESS from the imported source tree
FROM builder AS bess-build

ARG CPU=haswell
ARG MAKEFLAGS
ENV CPU=${CPU} MAKEFLAGS=${MAKEFLAGS} PLUGINS_DIR=plugins
ENV PKG_CONFIG_PATH=/usr/lib/pkgconfig:/usr/lib/x86_64-linux-gnu/pkgconfig:/usr/local/lib/pkgconfig:/usr/local/lib/x86_64-linux-gnu/pkgconfig
ENV BESS_LINK_DYNAMIC=1

WORKDIR /bess
COPY bess .
RUN cp -a protobuf /protobuf && \
    mkdir -p plugins && \
    mv sample_plugin plugins

RUN PLUGINS=$(find "$PLUGINS_DIR" -mindepth 1 -maxdepth 1 -type d) && \
    CMD="./build.py bess" && \
    for PLUGIN in $PLUGINS; do \
        CMD="$CMD --plugin \"$PLUGIN\""; \
    done && \
    eval "$CMD" && \
    cp bin/bessd /bin && \
    strip /bin/bessd && \
    mkdir -p /bin/modules && \
    cp core/modules/*.so /bin/modules && \
    mkdir -p /opt/bess && \
    cp -r bessctl pybess /opt/bess && \
    cp -a core/pb /pb

SHELL ["/bin/bash", "-o", "pipefail", "-c"]
# Copyright notices of the sources, shipped with the license texts in the image
RUN --mount=type=bind,source=conf,target=/conf \
    mkdir -p /licenses && \
    grep -rhIoE '(SPDX-FileCopyrightText:|Copyright)[ (].*[0-9]{4}.*' /bess /conf \
        > /licenses/COPYRIGHTS.txt && \
    sed -i 's/[[:space:]]*$//' /licenses/COPYRIGHTS.txt && \
    sort -u -o /licenses/COPYRIGHTS.txt /licenses/COPYRIGHTS.txt && \
    sed '/\*\//q' core/utils/http_parser.h > /licenses/http_parser-MIT.txt
RUN mkdir -p /staging/lib && \
    for lib in $(ldd /bin/bessd 2>/dev/null | grep -E '/usr/(local/)?lib' | awk '{print $3}'); do \
      cp -aL "${lib}"* /staging/lib/ 2>/dev/null || true; \
    done && \
    cp -aL /usr/lib/x86_64-linux-gnu/librte_*.so* /staging/lib/ 2>/dev/null || true && \
    mkdir -p /staging/opt/bess/lib/dpdk-pmds && \
    missing_pats="" && \
    for pat in librte_mempool_ring librte_bus_vdev librte_bus_pci; do \
      found=0; \
      for f in /staging/lib/"${pat}".so*; do \
        if [ -f "$f" ]; then \
          ln -sf "/usr/local/lib/x86_64-linux-gnu/$(basename "$f")" \
            /staging/opt/bess/lib/dpdk-pmds/; \
          found=1; \
        fi; \
      done; \
      if [ "$found" -eq 0 ]; then \
        echo "Required DPDK plugin not found: ${pat}" >&2; \
        missing_pats="yes"; \
      fi; \
    done && \
    for pat in librte_net_af_packet librte_net_af_xdp; do \
      found=0; \
      for f in /staging/lib/"${pat}".so*; do \
        if [ -f "$f" ]; then \
          ln -sf "/usr/local/lib/x86_64-linux-gnu/$(basename "$f")" \
            /staging/opt/bess/lib/dpdk-pmds/; \
          found=1; \
        fi; \
      done; \
      if [ "$found" -eq 0 ]; then \
        echo "Required DPDK net PMD not found: ${pat}" >&2; \
        missing_pats="yes"; \
      fi; \
    done && \
    for pat in librte_net_bond librte_net_e1000 librte_net_i40e \
               librte_net_iavf librte_net_ice librte_net_igc \
               librte_net_ixgbe librte_net_idpf librte_net_cpfl; do \
      for f in /staging/lib/"${pat}".so*; do \
        if [ -f "$f" ]; then \
          ln -sf "/usr/local/lib/x86_64-linux-gnu/$(basename "$f")" \
            /staging/opt/bess/lib/dpdk-pmds/; \
        fi; \
      done; \
    done && \
    if [ -n "$missing_pats" ]; then \
      echo "One or more required DPDK plugins are missing; failing build." >&2; \
      exit 1; \
    fi && \
    echo "DPDK PMD staging directory contents:" && \
    ls -la /staging/opt/bess/lib/dpdk-pmds/

# Stage bess: creates the runtime image of BESS
FROM ubuntu:26.04@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd AS bess

ENV DEBIAN_FRONTEND=noninteractive

WORKDIR /
COPY requirements.txt .
COPY bess/env/ansible.cfg /tmp/
COPY bess/env/runtime-deps.yml /tmp/
RUN apt-get update && apt-get install -y \
    --no-install-recommends \
    ansible \
    iproute2 \
    iptables \
    iputils-ping \
    python3-venv && \
    ANSIBLE_CONFIG=/tmp/ansible.cfg ansible-playbook /tmp/runtime-deps.yml \
        -i "localhost," -c local --tags runtime-apt && \
    apt-get purge -y ansible && \
    apt-get autoremove -y && \
    apt-get clean && \
    rm -rf /var/lib/apt/lists/* /tmp/ansible.cfg /tmp/runtime-deps.yml
COPY --from=bess-build /opt/bess /opt/bess
COPY --from=bess-build /bin/bessd /bin/bessd
COPY --from=bess-build /bin/modules /bin/modules
COPY --from=bess-build /protobuf /protobuf
COPY --from=bess-build /protobuf /bess/protobuf
COPY --from=bess-build /usr/bin/protoc /usr/local/bin/
COPY --from=bess-build /usr/include/google/protobuf /usr/local/include/google/protobuf
COPY conf /opt/bess/bessctl/conf
COPY LICENSE /licenses/Apache-2.0.txt
COPY LICENSES/Artistic-1.0-Perl.txt LICENSES/BSD-3-Clause.txt LICENSES/MIT.txt /licenses/
COPY bess/COPYING /licenses/BESS-COPYING.txt
COPY --from=bess-build /licenses/ /licenses/
RUN python3 -m venv /opt/bess/venv && \
    /opt/bess/venv/bin/pip install --no-cache-dir --require-hashes -r requirements.txt && \
    /opt/bess/venv/bin/pip check
RUN ln -s /opt/bess/bessctl/bessctl /bin

# NOTE: Copy the entire directory rather than individual library files because:
# - BESS and DPDK install their runtime libraries into /usr/local/lib/x86_64-linux-gnu/
# - The exact set of required shared objects may change between DPDK/BESS releases
# - Maintaining a fragile, version-specific list of libraries is error-prone
# - Image size impact has been evaluated and is acceptable for this component
COPY --from=bess-build /staging/lib/ /usr/local/lib/x86_64-linux-gnu/
COPY --from=bess-build /staging/opt/bess/lib/dpdk-pmds/ /opt/bess/lib/dpdk-pmds/
# BESS owns the staged PMD selection.  The final image only copies the selected
# directory and refreshes the dynamic linker cache.
RUN echo "DPDK PMD directory contents:"; \
    ls -la /opt/bess/lib/dpdk-pmds/; \
    ldconfig

# Build arguments for dynamic labels
ARG VERSION=dev
ARG VCS_URL=unknown
ARG VCS_REF=unknown
ARG BUILD_DATE=unknown

LABEL org.opencontainers.image.source="${VCS_URL}" \
    org.opencontainers.image.version="${VERSION}" \
    org.opencontainers.image.created="${BUILD_DATE}" \
    org.opencontainers.image.revision="${VCS_REF}" \
    org.opencontainers.image.url="${VCS_URL}" \
    org.opencontainers.image.title="upf-bess" \
    org.opencontainers.image.description="Aether 5G Core UPF-BESS Network Function" \
    org.opencontainers.image.authors="Aether SD-Core <dev@lists.aetherproject.org>" \
    org.opencontainers.image.vendor="Aether Project" \
    org.opencontainers.image.licenses="Apache-2.0 AND BSD-3-Clause AND (MIT OR Artistic-1.0-Perl)" \
    org.opencontainers.image.documentation="https://docs.sd-core.aetherproject.org/"

ENV PATH="/opt/bess/venv/bin:${PATH}"
ENV PYTHONPATH="/opt/bess"
WORKDIR /opt/bess/bessctl
ENTRYPOINT ["bessd", "-f"]

# Go BESS bindings (`make pb`, committed in pfcpiface/bess_pb) come from a
# pinned toolchain: protoc from the protoc-go stage, and protoc-gen-go and
# protoc-gen-go-grpc from the protoc-gen stage. Changing any of these
# versions changes the generated code; regenerate with `make pb` and commit
# the result. CI (.github/workflows/go-pb-drift.yml) fails if the committed
# bindings differ from what `make pb` produces.

# Stage protoc-go: pinned Protocol Buffers compiler for Go binding generation.
# BESS itself continues to build with Ubuntu's system protoc from bess-build.
FROM ubuntu:26.04@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd AS protoc-go
ARG TARGETARCH
ARG PROTOC_RELEASE=33.0
ARG PROTOC_CLI_VERSION=33.0
ARG PROTOC_SHA256_AMD64=d99c011b799e9e412064244f0be417e5d76c9b6ace13a2ac735330fa7d57ad8f
ARG PROTOC_SHA256_ARM64=4b96bc91f8b54d829b8c3ca2207ff1ceb774843321e4fa5a68502faece584272
# The generated code doesn't depend on the build host's architecture, so arm64
# hosts can run `make pb` natively with protoc's aarch_64 release.
RUN case "${TARGETARCH:-amd64}" in \
        amd64) protoc_arch=x86_64 protoc_sha256="${PROTOC_SHA256_AMD64}" ;; \
        arm64) protoc_arch=aarch_64 protoc_sha256="${PROTOC_SHA256_ARM64}" ;; \
        *) echo "unsupported architecture: ${TARGETARCH}" >&2 && exit 1 ;; \
    esac && \
    apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates curl unzip && \
    curl --fail --location --silent --show-error \
        --output /tmp/protoc.zip \
        "https://github.com/protocolbuffers/protobuf/releases/download/v${PROTOC_RELEASE}/protoc-${PROTOC_RELEASE}-linux-${protoc_arch}.zip" && \
    printf '%s  %s\n' "${protoc_sha256}" /tmp/protoc.zip > /tmp/protoc.sha256 && \
    sha256sum --check --strict /tmp/protoc.sha256 && \
    unzip -q /tmp/protoc.zip -d /opt/protoc && \
    test "$(/opt/protoc/bin/protoc --version)" = "libprotoc ${PROTOC_CLI_VERSION}" && \
    rm -rf /var/lib/apt/lists/* /tmp/protoc.zip /tmp/protoc.sha256

# Stage protoc-gen: pinned Go protobuf plugins.
FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS protoc-gen
RUN go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.10 && \
    go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.5.1

# Stage go-pb: Go bindings for the BESS protobufs. It needs only the .proto
# files, not a BESS build, so `make pb` and the CI drift check stay fast.
FROM protoc-gen AS go-pb
COPY --from=protoc-go /opt/protoc /opt/protoc
COPY bess/protobuf /protobuf

RUN mkdir /bess_pb && \
    /opt/protoc/bin/protoc -I /opt/protoc/include -I /protobuf/ \
    /protobuf/*.proto /protobuf/ports/*.proto \
    --go_opt=paths=source_relative --go_out=/bess_pb \
    --go-grpc_opt=paths=source_relative --go-grpc_out=/bess_pb

FROM bess-build AS py-pb
WORKDIR /
COPY requirements_pb.txt .
RUN apt-get update && apt-get install -y --no-install-recommends \
    python3-dev \
    python3-venv && \
    rm -rf /var/lib/apt/lists/*
RUN python3 -m venv /opt/py-pb-venv && \
    /opt/py-pb-venv/bin/pip install --no-cache-dir --require-hashes -r requirements_pb.txt && \
    /opt/py-pb-venv/bin/pip check
RUN mkdir /bess_pb && \
    /opt/py-pb-venv/bin/python -m grpc_tools.protoc -I /usr/include -I /protobuf/ \
    /protobuf/*.proto /protobuf/ports/*.proto \
    --python_out=/bess_pb \
    --grpc_python_out=/bess_pb

FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS pfcp-build
ARG GOFLAGS
WORKDIR /pfcpiface

COPY go.mod go.sum ./
# Vendor mode (GOFLAGS=-mod=vendor, see docs/developer-guide.md) builds from the
# vendor tree and may use local `replace` paths that don't exist in the image,
# so modules must not be downloaded.
RUN --mount=type=cache,target=/go/pkg/mod \
    case "$GOFLAGS" in \
      *-mod=vendor*) ;; \
      *) go mod download ;; \
    esac

# Only the packages cmd/pfcpiface and cmd/routectl import, so unrelated changes
# (bess/, docs/, tests) don't invalidate the build cache. The wildcard makes
# vendor/ optional.
COPY vendor* vendor/
COPY cmd/ cmd/
COPY logger/ logger/
COPY pfcpiface/ pfcpiface/
COPY pkg/ pkg/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" $GOFLAGS -o /bin/pfcpiface ./cmd/pfcpiface && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" $GOFLAGS -o /bin/routectl ./cmd/routectl
# Copyright notices of the sources, shipped with the license texts in the image
RUN --mount=type=bind,source=conf,target=/conf \
    mkdir -p /licenses && \
    grep -rhIoE '(SPDX-FileCopyrightText:|Copyright)[ (].*[0-9]{4}.*' cmd logger pfcpiface pkg /conf \
        > /licenses/COPYRIGHTS.txt && \
    sed -i 's/[[:space:]]*$//' /licenses/COPYRIGHTS.txt && \
    sort -u -o /licenses/COPYRIGHTS.txt /licenses/COPYRIGHTS.txt

# Stage pfcp: runtime image of pfcp agent towards SMF
FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS pfcp

# Unprivileged user (uid 1000) available for deployments that opt in with
# runAsUser. The image defaults to root because pfcpiface connects to unix
# sockets that bessd (root) creates in a shared volume; those sockets are not
# writable by other users, so the whole pod must switch users together.
RUN addgroup -S -g 1000 aether && adduser -S -u 1000 -G aether aether

COPY conf /opt/bess/bessctl/conf
COPY --chmod=755 --from=pfcp-build /bin/pfcpiface /bin
# The Go route controller, run in its own container in place of
# route_control.py (plans/route-control-go.md).
COPY --chmod=755 --from=pfcp-build /bin/routectl /bin
COPY LICENSE /licenses/Apache-2.0.txt
COPY LICENSES/BSD-3-Clause.txt /licenses/
COPY bess/COPYING /licenses/BESS-COPYING.txt
COPY --from=pfcp-build /licenses/COPYRIGHTS.txt /licenses/

# Build arguments for dynamic labels
ARG VERSION=dev
ARG VCS_URL=unknown
ARG VCS_REF=unknown
ARG BUILD_DATE=unknown

LABEL org.opencontainers.image.source="${VCS_URL}" \
    org.opencontainers.image.version="${VERSION}" \
    org.opencontainers.image.created="${BUILD_DATE}" \
    org.opencontainers.image.revision="${VCS_REF}" \
    org.opencontainers.image.url="${VCS_URL}" \
    org.opencontainers.image.title="pfcp" \
    org.opencontainers.image.description="Aether 5G Core PFCP Agent for User Plane Function" \
    org.opencontainers.image.authors="Aether SD-Core <dev@lists.aetherproject.org>" \
    org.opencontainers.image.vendor="Aether Project" \
    org.opencontainers.image.licenses="Apache-2.0 AND BSD-3-Clause" \
    org.opencontainers.image.documentation="https://docs.sd-core.aetherproject.org/"

ENTRYPOINT [ "/bin/pfcpiface" ]

# Stage pb: dummy stage for collecting protobufs
FROM scratch AS pb
COPY --from=go-pb /protobuf /protobuf
COPY --from=go-pb /bess_pb /bess_pb

# Stage ptf-pb: dummy stage for collecting python protobufs
FROM scratch AS ptf-pb
COPY --from=bess-build /protobuf /protobuf
COPY --from=py-pb /bess_pb /bess_pb

# Stage binaries: dummy stage for collecting artifacts
FROM scratch AS artifacts
COPY --from=bess /bin/bessd /
COPY --from=pfcp /bin/pfcpiface /
COPY --from=bess-build /protobuf /bess/protobuf
COPY --from=bess-build /pb /bess/pb
