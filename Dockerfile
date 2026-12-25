# Toolchain stage: Go, clang, protoc, Nim, nimble. CI publishes it with --target toolchain.
FROM golang:1.26.5-trixie AS toolchain

# Set environment variables to use Clang
ENV CC=clang
ENV CXX=clang++

RUN apt-get update \
    && apt-get install -y git bash make cmake llvm clang build-essential pkg-config curl xz-utils unzip \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*

# Install protoc from pre-built binaries
ARG PROTOC_VERSION=36.0
RUN set -eu && \
    DPKG_ARCH="$(dpkg --print-architecture)" && \
    case "$DPKG_ARCH" in \
    amd64) PROTOC_ARCH="x86_64" ;; \
    arm64) PROTOC_ARCH="aarch_64" ;; \
    *) echo "Unsupported architecture: $DPKG_ARCH" >&2; exit 1 ;; \
    esac && \
    curl -sSfL "https://github.com/protocolbuffers/protobuf/releases/download/v${PROTOC_VERSION}/protoc-${PROTOC_VERSION}-linux-${PROTOC_ARCH}.zip" -o /tmp/protoc.zip && \
    unzip -q /tmp/protoc.zip -d /usr/local bin/protoc 'include/*' && \
    rm /tmp/protoc.zip && \
    protoc --version

# Install Nim from pre-built binaries, taken from a release of github.com/nim-lang/nightlies
ARG NIM_VERSION=2.2.4
ARG NIM_RELEASE=2025-04-22-version-2-2-f7145dd26efeeeb6eeae6fff649db244d81b212d
ARG NIM_X64_SHA256=791802138aaf19c8579232c50b4998ce2ae2928b791127ce5b4ef3c7af53fb46
ARG NIM_ARM64_SHA256=62b9cc99c8e3e5fe6c7b0f6657cb7a656822066a527344aab6c1c1dbc61cc0fe
RUN set -eu && \
    DPKG_ARCH="$(dpkg --print-architecture)" && \
    case "$DPKG_ARCH" in \
    amd64) NIM_ARCH="x64"; NIM_SHA256="$NIM_X64_SHA256" ;; \
    arm64) NIM_ARCH="arm64"; NIM_SHA256="$NIM_ARM64_SHA256" ;; \
    *) echo "Unsupported architecture: $DPKG_ARCH" >&2; exit 1 ;; \
    esac && \
    curl -sSfL -o /tmp/nim.tar.xz \
    "https://github.com/nim-lang/nightlies/releases/download/${NIM_RELEASE}/nim-${NIM_VERSION}-linux_${NIM_ARCH}.tar.xz" && \
    echo "${NIM_SHA256}  /tmp/nim.tar.xz" | sha256sum -c - && \
    mkdir -p /opt/nim && \
    tar -xJf /tmp/nim.tar.xz -C /opt/nim --strip-components=1 && \
    rm /tmp/nim.tar.xz && \
    /opt/nim/bin/nim --version

ENV PATH="/opt/nim/bin:${PATH}"

# Nimble builds the Nim libraries with the Nim installed below; the one above builds logos-storage.
# .github/actions/versions parses the FROM line and the ARG *_VERSION lines of this stage.
ARG NIMBLE_VERSION=0.26.1
RUN set -eu && \
    case "$(dpkg --print-architecture)" in \
    amd64) NIMBLE_ARCH="linux_x64" ;; \
    arm64) NIMBLE_ARCH="linux_aarch64" ;; \
    *) echo "ERROR: unsupported architecture" >&2; exit 1 ;; \
    esac; \
    mkdir -p /opt/nimble/bin && \
    curl -sSfL -o /tmp/nimble.tar.gz \
    "https://github.com/nim-lang/nimble/releases/download/v${NIMBLE_VERSION}/nimble-${NIMBLE_ARCH}.tar.gz" && \
    tar -xzf /tmp/nimble.tar.gz -C /opt/nimble/bin && \
    rm /tmp/nimble.tar.gz && \
    chmod +x /opt/nimble/bin/nimble

ENV PATH="/opt/nimble/bin:${PATH}"

# The Nim status_go.nimble requires for libsds and libtkl.
ARG NIM_LIBS_VERSION=2.2.12
ARG NIM_LIBS_RELEASE=2026-09-08-version-2-2-8e8fbf60693418dc95bb0d762fd660231d08a583
ARG NIM_LIBS_X64_SHA256=7df1611449a6842af69322aa2c1206942982650a5f6bc0d37bc8ec109932f638
ARG NIM_LIBS_ARM64_SHA256=3dc04191af72a8310cf1c8ffb6f772cc3716fc5f264bc7c453ab4aecb4085221
RUN set -eu && \
    case "$(dpkg --print-architecture)" in \
    amd64) NIM_LIBS_ARCH=x64; NIM_LIBS_SHA256="$NIM_LIBS_X64_SHA256" ;; \
    arm64) NIM_LIBS_ARCH=arm64; NIM_LIBS_SHA256="$NIM_LIBS_ARM64_SHA256" ;; \
    *) echo "ERROR: unsupported architecture" >&2; exit 1 ;; \
    esac && \
    curl -sSfL -o /tmp/nim.tar.xz \
    "https://github.com/nim-lang/nightlies/releases/download/${NIM_LIBS_RELEASE}/nim-${NIM_LIBS_VERSION}-linux_${NIM_LIBS_ARCH}.tar.xz" && \
    echo "${NIM_LIBS_SHA256}  /tmp/nim.tar.xz" | sha256sum -c - && \
    mkdir -p /opt/nim-libs && \
    tar -xJf /tmp/nim.tar.xz -C /opt/nim-libs --strip-components=1 && \
    rm /tmp/nim.tar.xz && \
    /opt/nim-libs/bin/nim --version
# nim.mk reads both. With --nim, nimble does not need the list of Nim versions from nim-lang.org.
ENV NIM=/opt/nim-libs/bin/nim
ENV NIMBLE="nimble --nim:/opt/nim-libs/bin/nim"

# Build status-go in the toolchain container
FROM toolchain AS builder

ARG build_tags='gowaku_no_rln'
ARG build_flags=''
ARG build_target='cmd'
ARG use_logos_storage='false'

RUN mkdir -p /go/src/github.com/status-im/status-go
WORKDIR /go/src/github.com/status-im/status-go

ADD go.mod go.sum ./
RUN go mod download

ADD . .
ARG cache_id='local'
ARG enable_go_cache=true

RUN if [ "$enable_go_cache" = "true" ]; then \
    go env -w GOCACHE=/root/.cache/go-build; \
    fi
ARG use_torrent=false
# A build-context directory with a libstorage built earlier; without one it is built here.
ARG prebuilt_libs=''
# libstorage without -march=native: the image runs on other machines than the one that builds it.
RUN --mount=type=cache,target="/root/.cache/go-build",id=statusgo-build-$cache_id \
    libs="$PWD/${prebuilt_libs:-none}"; \
    [ ! -f "$libs/libstorage.so" ] || storage="LOGOS_STORAGE_LIB_DIR=$libs LOGOS_STORAGE_INC_DIR=$libs/library"; \
    make $build_target BUILD_TAGS="$build_tags" BUILD_FLAGS="$build_flags" USE_LOGOS_STORAGE="$use_logos_storage" USE_TORRENT="$use_torrent" \
    STORAGE_LIB_PARAMS=-d:disableMarchNative ${storage:-}

# Stage runtime shared libraries required by built binaries.
RUN mkdir -p /tmp/status-runtime-libs \
    && for lib in build/libsds.so ../logos-storage-nim/build/libstorage.so \
        "${prebuilt_libs:-none}/libstorage.so"; do \
    if [ -f "$lib" ]; then cp "$lib" /tmp/status-runtime-libs/; fi; \
    done \
    && test -f /tmp/status-runtime-libs/libsds.so

# Copy binaries to the second image
FROM debian:trixie-slim

LABEL maintainer="support@status.im"
LABEL source="https://github.com/status-im/status-go"
LABEL description="status-go is an underlying part of Status - a browser, messenger, and gateway to a decentralized world."

RUN apt-get update \
 && apt-get install -y ca-certificates bash curl python3 libgomp1 \
 && apt-get clean \
 && rm -rf /var/lib/apt/lists/*

RUN mkdir -p /usr/status-user && chmod -R 777 /usr/status-user
RUN mkdir -p /static/configs

COPY --from=builder /go/src/github.com/status-im/status-go/build/bin/status-backend /usr/local/bin/
COPY --from=builder /go/src/github.com/status-im/status-go/build/bin/push-notification-server /usr/local/bin/
COPY --from=builder /go/src/github.com/status-im/status-go/test/functional/waku_configs/* /static/configs/
COPY --from=builder /tmp/status-runtime-libs/ /usr/local/lib/

ENV LD_LIBRARY_PATH=/usr/local/lib/

EXPOSE 8080 8545 30303 30303/udp 30304/udp

CMD ["status-backend", "--help"]
