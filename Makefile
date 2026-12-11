.PHONY: statusgo all test clean help
.PHONY: statusgo-ios-library statusgo-android-library
.PHONY: build-libsds clean-libsds rebuild-libsds
.PHONY: clone-storage build-storage clean-storage test-storage test-torrent
.PHONY: history-archive-help

# Clear any GOROOT set outside of the Nix shell
export GOROOT=

# This is a code for automatic help generator.
# It supports ANSI colors and categories.
# To add new item into help output, simply add comments
# starting with '##'. To add category, use @category.
GREEN  := $(shell printf "\e[32m")
WHITE  := $(shell printf "\e[37m")
YELLOW := $(shell printf "\e[33m")
RESET  := $(shell printf "\e[0m")
HELP_FUN = \
		   %help; \
		   while(<>) { push @{$$help{$$2 // 'options'}}, [$$1, $$3] if /^([a-zA-Z0-9\-]+)\s*:.*\#\#(?:@([a-zA-Z\-]+))?\s(.*)$$/ }; \
		   print "Usage: make [target]\n\n"; \
		   for (sort keys %help) { \
			   print "${WHITE}$$_:${RESET}\n"; \
			   for (@{$$help{$$_}}) { \
				   $$sep = " " x (32 - length $$_->[0]); \
				   print "  ${YELLOW}$$_->[0]${RESET}$$sep${GREEN}$$_->[1]${RESET}\n"; \
			   }; \
			   print "\n"; \
		   }

help: SHELL := /bin/sh
help: ##@other Show this help
	@perl -e '$(HELP_FUN)' $(MAKEFILE_LIST)

RELEASE_TAG ?= $(shell ./scripts/version.sh)
RELEASE_DIR ?= /tmp/release-$(RELEASE_TAG)
GOLANGCI_BINARY = golangci-lint

ifeq ($(OS),Windows_NT)     # is Windows_NT on XP, 2000, 7, Vista, 10...
 detected_OS := Windows
else ifdef OS
 detected_OS := $(OS)
else
 detected_OS := $(strip $(shell uname))
endif

ifeq ($(detected_OS),Windows)
    MAKE_SHELL := bash
else
    MAKE_SHELL := /bin/bash
endif

ifeq ($(MAKECMDGOALS),statusgo-android-library)
    ARCH ?= arm64
    ANDROID_NDK_ROOT ?= $(shell find /nix/store -path "*android-sdk-ndk-27.2.12479018/libexec/android-sdk/ndk/27.2.12479018" -type d 2>/dev/null | head -1)
    ANDROID_API ?= 28
    HOST_OS ?= linux
    ifeq ($(ARCH),x86_64)
        MOBILE_GOARCH := amd64
        ANDROID_CLANG_TARGET := x86_64-linux-android$(ANDROID_API)
    else
        MOBILE_GOARCH := $(ARCH)
        ANDROID_CLANG_TARGET := aarch64-linux-android$(ANDROID_API)
    endif
    ANDROID_BUILD_FLAGS := CC="$(ANDROID_NDK_ROOT)/toolchains/llvm/prebuilt/$(HOST_OS)-x86_64/bin/clang --target=$(ANDROID_CLANG_TARGET) --sysroot=$(ANDROID_NDK_ROOT)/toolchains/llvm/prebuilt/$(HOST_OS)-x86_64/sysroot" CGO_ENABLED=1 GOOS=android GOARCH=$(MOBILE_GOARCH)
    CGO_CFLAGS+=-Os -flto -fembed-bitcode
    CGO_LDFLAGS+=-Os -flto
endif

ifeq ($(MAKECMDGOALS),statusgo-ios-library)
    ARCH ?= arm64
    IPHONE_SDK ?= iphoneos
    # Apple Silicon simulators require iOS 14; devices and Intel retain iOS 13.
    IOS_TARGET ?= $(if $(filter iphonesimulator-arm64,$(IPHONE_SDK)-$(ARCH)),14.0,13.0)
    ifeq ($(ARCH),x86_64)
        MOBILE_GOARCH := amd64
    else
        MOBILE_GOARCH := $(ARCH)
    endif
    IOS_BUILD_FLAGS := CGO_ENABLED=1 GOOS=ios GOARCH=$(MOBILE_GOARCH)
    CGO_CFLAGS+=-Os -flto -arch $(ARCH) -isysroot $$(xcrun --sdk $(IPHONE_SDK) --show-sdk-path) -miphoneos-version-min=$(IOS_TARGET) -fembed-bitcode
    CGO_LDFLAGS+=-Os -flto
endif

ifeq ($(detected_OS),Darwin)
 GOBIN_SHARED_LIB_EXT := dylib
 LIB_EXT := dylib
 GOBIN_SHARED_LIB_CFLAGS := CGO_ENABLED=1 GOOS=darwin
 CGO_CFLAGS+=-I/$(JAVA_HOME)/include -I/$(JAVA_HOME)/include/darwin
else ifeq ($(detected_OS),Windows)
 GOBIN_SHARED_LIB_EXT := dll
 LIB_EXT := dll
else ifeq ($(detected_OS),Linux)
 GOBIN_SHARED_LIB_EXT := so
 LIB_EXT := so
 CGO_LDFLAGS += "-Wl,-soname,libstatus.so.0"
endif
export GOPATH ?= $(HOME)/go

export GOPROXY ?= https://proxy.golang.org|direct

GIT_ROOT ?= $(dir $(realpath $(lastword $(MAKEFILE_LIST))))
GIT_HOOKS_DIR ?= $(shell git -C "$(GIT_ROOT)" rev-parse --git-path hooks)
GIT_COMMIT ?= $(shell git rev-parse --short HEAD)
GIT_AUTHOR ?= $(shell git config user.email || echo $$USER)

BUILD_TAGS ?= gowaku_no_rln

# Every wallet build uses the pinned native token catalogue.
TOKEN_ENV = CGO_CFLAGS='$(CGO_CFLAGS)' CGO_LDFLAGS='$(CGO_LDFLAGS)' bash scripts/tkl_env.sh
MOBILE_BUILD_TAGS := gowaku_no_rln nowatchdog disable_torrent
# The dev shell's prebuilt token library targets the host, not a mobile SDK.
ANDROID_TOKEN_ENV = env -u NIM_TKL_INC_DIR -u NIM_TKL_LIB_DIR ANDROID_NDK_ROOT="$(ANDROID_NDK_ROOT)" ANDROID_API="$(ANDROID_API)" TKL_HIDE_EXPORTS=1 bash scripts/tkl_env.sh
IOS_TOKEN_ENV = env -u NIM_TKL_INC_DIR -u NIM_TKL_LIB_DIR IPHONE_SDK="$(IPHONE_SDK)" IOS_TARGET="$(IOS_TARGET)" bash scripts/tkl_env.sh
IOS_TOKEN_ARCHIVE = env NIM_BUNDLE_ARCHIVES="$(NIM_DELIVERY_IOS)" bash scripts/tkl_bundle_archive.sh build/bin/libstatus.a

# `nim-sds` variables
#
# Option 1 (default): Nimble builds libsds into build/. status_go.nimble pins the revision.
# Option 2: Provide NIM_SDS_LIB_DIR and NIM_SDS_INC_DIR (used by Nix).

ifdef NIM_SDS_LIB_DIR
ifdef NIM_SDS_INC_DIR
    # External lib/include approach (e.g. used in Nix)
    NIM_SDS_BUILD_FROM_SOURCE := false
else
    $(error NIM_SDS_INC_DIR must be provided when NIM_SDS_LIB_DIR is set)
endif
else
    # Nimble approach
    NIM_SDS_LIB_DIR := $(CURDIR)/build
    NIM_SDS_INC_DIR := $(CURDIR)/build
    NIM_SDS_BUILD_FROM_SOURCE := true
endif

include nim.mk

LIBSDS ?= $(NIM_SDS_LIB_DIR)/libsds.$(LIB_EXT)
CGO_CFLAGS+=-I$(NIM_SDS_INC_DIR)
CGO_LDFLAGS+=-L$(NIM_SDS_LIB_DIR) -lsds

# `logos-delivery` variables
#
# Option 1 (default): the sealed liblogosdelivery, built from this resolution.
# Option 2: Provide NIM_DELIVERY_LIB_DIR (used by Nix).
NIM_DELIVERY_DIR = $(CURDIR)/build/delivery
ifdef NIM_DELIVERY_LIB_DIR
    NIM_DELIVERY_BUILD_FROM_SOURCE := false
else
    NIM_DELIVERY_LIB_DIR := $(NIM_DELIVERY_DIR)/desktop/link
    NIM_DELIVERY_BUILD_FROM_SOURCE := true
endif

LIBLOGOSDELIVERY ?= $(NIM_DELIVERY_LIB_DIR)/liblogosdelivery.a
# The C++ runtime (Leopard-RS) and the system libraries Nim would link.
NIM_DELIVERY_SYSTEM_LIBS_Darwin = -lc++ -framework Security
NIM_DELIVERY_SYSTEM_LIBS_Linux = -lstdc++ -lm -lrt -ldl -lpthread
NIM_DELIVERY_SYSTEM_LIBS_Windows = -lstdc++ -lws2_32 -liphlpapi -lbcrypt
NIM_DELIVERY_SYSTEM_LIBS = $(NIM_DELIVERY_SYSTEM_LIBS_$(detected_OS))
CGO_LDFLAGS+=-L$(NIM_DELIVERY_LIB_DIR) -llogosdelivery $(NIM_DELIVERY_SYSTEM_LIBS)

# `logos-storage` variables (opt-in)
USE_LOGOS_STORAGE ?= false
USE_TORRENT ?= false
LOGOS_STORAGE_VERSION ?= 3c09f008bb5266a669fd19f18368f9e8b861b664
LOGOS_STORAGE_SOURCE_DIR ?= $(GIT_ROOT)/../logos-storage-nim

# Option 1: Provide LOGOS_STORAGE_SOURCE_DIR. Make force-reclones a fresh copy (with submodules)
# to guarantee a clean checkout on every build.
# Option 2: Provide LOGOS_STORAGE_LIB_DIR and LOGOS_STORAGE_INC_DIR.
ifdef LOGOS_STORAGE_LIB_DIR
ifdef LOGOS_STORAGE_INC_DIR
    LOGOS_STORAGE_BUILD_FROM_SOURCE := false
else
    $(error LOGOS_STORAGE_INC_DIR must be provided when LOGOS_STORAGE_LIB_DIR is set)
endif
else
    LOGOS_STORAGE_LIB_DIR := $(LOGOS_STORAGE_SOURCE_DIR)/build
    LOGOS_STORAGE_INC_DIR := $(LOGOS_STORAGE_SOURCE_DIR)/library
    LOGOS_STORAGE_BUILD_FROM_SOURCE := true
endif

LIBSTORAGE ?= $(LOGOS_STORAGE_LIB_DIR)/libstorage.$(LIB_EXT)

RUNTIME_LIB_DIRS := $(NIM_SDS_LIB_DIR)
LOGOS_STORAGE_BUILD_DEPS :=
ifeq ($(USE_LOGOS_STORAGE),true)
	override BUILD_TAGS += use_logos_storage
	CGO_CFLAGS += -I$(LOGOS_STORAGE_INC_DIR)
	CGO_LDFLAGS += -L$(LOGOS_STORAGE_LIB_DIR) -lstorage -Wl,-rpath,$(LOGOS_STORAGE_LIB_DIR)
	RUNTIME_LIB_DIRS := $(LOGOS_STORAGE_LIB_DIR):$(RUNTIME_LIB_DIRS)
	LOGOS_STORAGE_BUILD_DEPS += $(LIBSTORAGE)
endif

ifeq ($(USE_TORRENT),true)
	override BUILD_TAGS += use_torrent
endif

clone-storage: ##@build Clone or update logos-storage-nim
ifeq ($(LOGOS_STORAGE_BUILD_FROM_SOURCE),true)
	@echo "Cloning or updating logos-storage-nim ..."
	if [ ! -d "$(LOGOS_STORAGE_SOURCE_DIR)" ]; then \
		git clone --recurse-submodules https://github.com/logos-storage/logos-storage-nim.git "$(LOGOS_STORAGE_SOURCE_DIR)"; \
	else \
		cd "$(LOGOS_STORAGE_SOURCE_DIR)" && git fetch --tags; \
	fi
	cd "$(LOGOS_STORAGE_SOURCE_DIR)" && \
		git switch --no-recurse-submodules --force --detach "$(LOGOS_STORAGE_VERSION)" && \
		git clean -fdx && \
		git submodule update --init --recursive --force
endif

$(LIBSTORAGE): clone-storage
ifeq ($(LOGOS_STORAGE_BUILD_FROM_SOURCE),true)
	@echo "Building logos-storage: $(LIBSTORAGE)"
	$(MAKE) -C $(LOGOS_STORAGE_SOURCE_DIR) libstorage USE_SYSTEM_NIM=$(USE_SYSTEM_NIM) SHELL=$(MAKE_SHELL)
	@test -f $(LIBSTORAGE) || (echo "Error: libstorage not found at $(LIBSTORAGE) after build" && exit 1)
else
	@test -f $(LIBSTORAGE) || (echo "Error: libstorage not found at $(LIBSTORAGE)" && exit 1)
endif

build-storage: $(LIBSTORAGE)

clean-storage: ##@other Remove built native libstorage artifacts
ifeq ($(LOGOS_STORAGE_BUILD_FROM_SOURCE),true)
	@rm -f "$(LOGOS_STORAGE_LIB_DIR)"/libstorage.*
endif

STORAGE_TEST_ENV := LD_LIBRARY_PATH="$(LOGOS_STORAGE_LIB_DIR):$(RUNTIME_LIB_DIRS)" \
	CGO_LDFLAGS="$(CGO_LDFLAGS) -L$(LOGOS_STORAGE_LIB_DIR) -lstorage -Wl,-rpath,$(LOGOS_STORAGE_LIB_DIR)" \
	CGO_CFLAGS="$(CGO_CFLAGS) -I$(LOGOS_STORAGE_INC_DIR)"
STORAGE_TEST_TAGS := use_logos_storage $(BUILD_TAGS) gowaku_skip_migrations

test-storage: build-storage $(LIBSDS) $(LIBLOGOSDELIVERY) generate ##@tests Run logosstorage package tests via gotestsum
	$(STORAGE_TEST_ENV) bash scripts/tkl_env.sh go tool gotestsum --packages="./pkg/services/logosstorage" -f testname -- -count 1 -tags "$(STORAGE_TEST_TAGS)"
	$(STORAGE_TEST_ENV) bash scripts/tkl_env.sh go tool gotestsum --packages="./internal/protocol/communities/archive/logosstorage" -f testname -- -count 1 -tags "$(STORAGE_TEST_TAGS)"
	$(STORAGE_TEST_ENV) bash scripts/tkl_env.sh go tool gotestsum --packages="./internal/protocol" -f testname -- -count 1 -tags "$(STORAGE_TEST_TAGS)" \
	-run TestMessengerCommunitiesTokenPermissionsSuite/TestUploadDownloadLogosStorageHistoryArchives

TORRENT_TEST_ENV := LD_LIBRARY_PATH="$(RUNTIME_LIB_DIRS)" \
	CGO_LDFLAGS="$(CGO_LDFLAGS)" \
	CGO_CFLAGS="$(CGO_CFLAGS)"
TORRENT_TEST_TAGS := $(BUILD_TAGS) use_torrent gowaku_skip_migrations

test-torrent: $(LIBSDS) $(LIBLOGOSDELIVERY) generate ##@tests Run torrent archive package tests via gotestsum
	$(TORRENT_TEST_ENV) bash scripts/tkl_env.sh go tool gotestsum --packages="./internal/protocol/communities/archive/torrent" -f testname -- -count 1 -tags "$(TORRENT_TEST_TAGS)"
	$(TORRENT_TEST_ENV) bash scripts/tkl_env.sh go tool gotestsum --packages="./internal/protocol" -f testname -- -count 1 -tags "$(TORRENT_TEST_TAGS)" \
	-run TestMessengerCommunitiesTokenPermissionsSuite/TestImportDecryptedArchiveMessages

history-archive-help: ##@build Show history archive build/test toggles and env vars
	@cat internal/protocol/communities/archive/README.md

# mbedtls configuration for go-sqlcipher
ifeq ($(detected_OS),Windows)
 # On Windows, use portable C implementations and add -Werror=implicit-function-declaration workaround
 CGO_CFLAGS+=-Wno-implicit-function-declaration
endif

# Common flags

BUILD_FLAGS ?= -ldflags=""
BUILD_FLAGS_MOBILE ?=

networkid ?= StatusChain

DOCKER_IMAGE_NAME ?= statusteam/status-go
DOCKER_IMAGE_CUSTOM_TAG ?= $(RELEASE_TAG)
DOCKER_TEST_WORKDIR = /go/src/github.com/status-im/status-go/
DOCKER_TEST_IMAGE = golang:1.26.5-trixie

GO_CMD_PATHS := $(filter-out library, $(wildcard cmd/*))
GO_CMD_NAMES := $(notdir $(GO_CMD_PATHS))
GO_CMD_BUILDS := $(addprefix build/bin/, $(GO_CMD_NAMES))

# Location of symlinks to derivations that should not be garbage collected
export _NIX_GCROOTS = ./.nix-gcroots

#----------------
# Nix targets
#----------------

# Use $(call sh, <COMMAND>) instead of $(shell <COMMAND>) to avoid
# invoking a Nix shell when normal shell will suffice, it's faster.
# This works because it's defined before we set SHELL to Nix one.
define sh
$(shell $(1))
endef

# TODO: Define more specific shells.
ifneq ($(detected_OS),Windows)
# No need for shell.sh script anymore, we use nix develop directly
endif

shell: ##@prepare Enter into a pre-configured shell
ifndef IN_NIX_SHELL
	@echo "Entering nix development environment..."
	@nix --extra-experimental-features 'nix-command flakes' develop
else
	@echo -e "$(YELLOW)Nix shell is already active$(RESET)"
endif

nix-repl: SHELL := /bin/sh
nix-repl: ##@nix Start an interactive Nix REPL
	nix repl --file flake.nix

nix-gc-protected: SHELL := /bin/sh
nix-gc-protected:
	@echo -e "$(YELLOW)The following paths are protected:$(RESET)" && \
	ls -1 $(_NIX_GCROOTS) | sed 's/^/ - /'

nix-upgrade: SHELL := /bin/sh
nix-upgrade: ##@nix Upgrade Nix interpreter to current version.
	nix/scripts/upgrade.sh

nix-gc: nix-gc-protected ##@nix Garbage collect all packages older than 20 days from /nix/store
	nix-store --gc

nix-clean: ##@nix Remove all status-mobile build artifacts from /nix/store
	nix/scripts/clean.sh

nix-purge: SHELL := /bin/sh
nix-purge: ##@nix Completely remove Nix setup, including /nix directory
	nix/scripts/purge.sh

#----------------
# General targets
#----------------
all: $(GO_CMD_NAMES)

.PHONY: $(GO_CMD_NAMES) $(GO_CMD_PATHS) $(GO_CMD_BUILDS)
$(GO_CMD_BUILDS): generate $(LOGOS_STORAGE_BUILD_DEPS) $(LIBSDS) $(LIBLOGOSDELIVERY)
$(GO_CMD_BUILDS): ##@build Build any Go project from cmd folder
	CGO_LDFLAGS="$(CGO_LDFLAGS)" CGO_CFLAGS="$(CGO_CFLAGS)" \
	$(TOKEN_ENV) go build -v \
		-tags '$(BUILD_TAGS)' $(BUILD_FLAGS) \
		-o ./$@ ./cmd/$(notdir $@)
	@echo "Compilation done."
	@echo "Run \"build/bin/$(notdir $@) -h\" to view available commands."

# logos-storage builds with nimbus-build-system: USE_SYSTEM_NIM=1 makes it use
# the Nim on PATH instead of compiling its own.
USE_SYSTEM_NIM ?= 1

# libsds targets

# libsds.h includes generated/sds.h; both go next to the library.
NIM_SDS_LIBRARY = $(call NIM_PKG_DIR,sds)/library
NIM_SDS_BUILD = $(call NIM_COMPILE,$(NIM_SDS_LIBRARY)/libsds.nim,$(1),$(2),-d:ffiOutputDir=\"$(NIM_LIB_DIR)/generated\" $(3)) && \
	cp "$(NIM_SDS_LIBRARY)/libsds.h" "$(NIM_LIB_DIR)/"

# Each target builds in its own directory, with its own nimcache, and rebuilds
# only when something changed. The result is copied to NIM_SDS_LIB_DIR, where
# the Go build and status-app take it.
NIM_SDS_TARGETS_DIR = $(NIM_SDS_LIB_DIR)/sds
NIM_SDS_DESKTOP_OS = $(if $(filter Darwin,$(detected_OS)),macos,$(if $(filter Windows,$(detected_OS)),windows,linux))
NIM_SDS_DESKTOP_DIR = $(NIM_SDS_TARGETS_DIR)/$(NIM_SDS_DESKTOP_OS)-$(or $(ARCH),$(shell uname -m))
# Named before ARCH is checked, which the build itself does.
NIM_SDS_ANDROID_DIR = $(NIM_SDS_TARGETS_DIR)/android-$(or $(ARCH),unset)
NIM_SDS_IOS_DIR = $(NIM_SDS_TARGETS_DIR)/$(NIM_IOS_SDK)-$(NIM_IOS_ARCH)
# $(call NIM_SDS_PUBLISH,<library file>)
NIM_SDS_PUBLISH = { cmp -s "$(1)" "$(NIM_SDS_LIB_DIR)/$(notdir $(1))" || cp "$(1)" "$(NIM_SDS_LIB_DIR)/"; } && \
	cp "$(dir $(1))libsds.h" "$(NIM_SDS_LIB_DIR)/" && mkdir -p "$(NIM_SDS_LIB_DIR)/generated" && \
	cp "$(dir $(1))generated/"*.h "$(NIM_SDS_LIB_DIR)/generated/"

ifeq ($(NIM_SDS_BUILD_FROM_SOURCE),true)
$(LIBSDS): $(NIM_SDS_DESKTOP_DIR)/libsds.$(LIB_EXT)
	@$(call NIM_SDS_PUBLISH,$<)
else
$(LIBSDS):
	@test -f $(LIBSDS) || (echo "Error: libsds not found at $(LIBSDS)" && exit 1)
endif

build-libsds: $(LIBSDS)

$(NIM_SDS_TARGETS_DIR)/%: NIM_LIB_DIR = $(patsubst %/,%,$(dir $@))
$(NIM_SDS_DESKTOP_DIR)/%: NIM_PARAMS ?= $(NIM_POLICY_DESKTOP)
$(NIM_SDS_TARGETS_DIR)/android-%: NIM_FLAGS = $(NIM_FLAGS_ANDROID)
$(NIM_SDS_TARGETS_DIR)/android-%: NIM_PARAMS ?= $(NIM_POLICY_ANDROID)
$(NIM_SDS_TARGETS_DIR)/iphone%: NIM_FLAGS = $(NIM_FLAGS_IOS)
$(NIM_SDS_TARGETS_DIR)/iphone%: NIM_PARAMS ?= $(NIM_POLICY_IOS)

$(NIM_SDS_DESKTOP_DIR)/libsds.$(LIB_EXT): nimble.paths FORCE
	@$(call NIM_BUILD_IF_CHANGED,$@,echo "Building nim-sds: $@" && $(call NIM_SDS_BUILD,lib,$(notdir $@)))

$(NIM_SDS_TARGETS_DIR)/android-%/libsds.so: nimble.paths FORCE
	@$(call NIM_BUILD_IF_CHANGED,$@,$(call NIM_SDS_BUILD,lib,libsds.so))

# Static, next to other Nim runtimes in one image: sealed, from the objects of
# a fresh nimcache.
$(NIM_SDS_TARGETS_DIR)/iphone%/libsds.a: nimble.paths FORCE
	@$(call NIM_BUILD_IF_CHANGED,$@,rm -rf "$(NIM_LIB_DIR)/nimcache" && \
		$(call NIM_SDS_BUILD,staticlib,libsds.a,--noLinking --passC:-fvisibility=hidden --passC:-fno-common) && \
		$(call NIM_SEAL,sds_,$@))

build-libsds-android: $(NIM_SDS_ANDROID_DIR)/libsds.so
	$(call NIM_SDS_PUBLISH,$<)

build-libsds-ios: $(NIM_SDS_IOS_DIR)/libsds.a
	$(call NIM_SDS_PUBLISH,$<)

clean-libsds:
	@echo "Removing libsds"
	rm -rf $(LIBSDS) $(NIM_SDS_TARGETS_DIR)

rebuild-libsds: | clean-libsds $(LIBSDS)

# Status-go targets

statusgo: ##@build Build status-go as status-backend server
statusgo: build/bin/status-backend

status-backend: ##@build Build status-backend to run status-go as HTTP server
status-backend: build/bin/status-backend

run-status-backend: PORT ?= 0
run-status-backend: $(LIBSDS) $(LIBLOGOSDELIVERY)
run-status-backend: generate
run-status-backend: ##@run Start status-backend server listening to localhost:PORT
	LD_LIBRARY_PATH="$(NIM_SDS_LIB_DIR)" CGO_LDFLAGS="$(CGO_LDFLAGS)" CGO_CFLAGS="$(CGO_CFLAGS)" \
	$(TOKEN_ENV) go run -mod=mod ./cmd/status-backend --address localhost:${PORT}

push-notification-server: ##@build Build push-notification-server
push-notification-server: build/bin/push-notification-server

cmd: ##@build Build all public apps in ./cmd
cmd: status-backend push-notification-server

status-go-deps:
	go clean -cache || true
	go clean -modcache || true

# GOOS and GOARCH are essential to generate cbindings when cross compiling on macos
GO_HOST_ENV = GOOS=$(shell go env GOHOSTOS) GOARCH=$(shell go env GOHOSTARCH)

statusgo-c-bindings: STATUS_GO_BINDINGS_PATH ?= build/bin/statusgo-lib
statusgo-c-bindings:
	@## tools/generate-cbindings/README.md explains the magic incantation behind this
	mkdir -p $(STATUS_GO_BINDINGS_PATH)
	$(GO_HOST_ENV) go run ./tools/generate-cbindings > $(STATUS_GO_BINDINGS_PATH)/main.go

statusgo-stub-bindings: STATUS_GO_STUB_BINDINGS_OUT ?= build/bin
statusgo-stub-bindings: STATUS_GO_STUB_BINDINGS_HEADER ?= build/bin/libstatus.h
statusgo-stub-bindings:
	@## Generate stub bindings based on libstatus.h
	mkdir -p $(STATUS_GO_STUB_BINDINGS_OUT)
	go run ./tools/generate-stub-bindings \
		--header $(STATUS_GO_STUB_BINDINGS_HEADER) \
		--out-dir $(STATUS_GO_STUB_BINDINGS_OUT)

statusgo-library: STATUS_GO_BINDINGS_PATH ?= build/bin/statusgo-lib
statusgo-library: STATUS_GO_LIBRARY_OUT ?= build/bin
statusgo-library: TOKEN_STATIC_BUILD = $(TOKEN_ENV) env NIM_BUNDLE_ARCHIVES="$(LIBLOGOSDELIVERY)" bash scripts/tkl_bundle_archive.sh "$(STATUS_GO_LIBRARY_OUT)/libstatus.a"
statusgo-library: generate
statusgo-library: statusgo-c-bindings $(LIBSDS) $(LIBLOGOSDELIVERY)  ##@cross-compile Build status-go as static library for current platform
	@echo "Building static library..."
	CGO_LDFLAGS='$(CGO_LDFLAGS)' CGO_CFLAGS='$(CGO_CFLAGS)' \
	$(TOKEN_STATIC_BUILD) go build \
		-tags '$(BUILD_TAGS)' \
		$(BUILD_FLAGS) \
		-buildmode=c-archive \
		-o $(STATUS_GO_LIBRARY_OUT)/libstatus.a \
		"$(STATUS_GO_BINDINGS_PATH)/main.go"
	@echo "Static library built: $(STATUS_GO_LIBRARY_OUT)/libstatus.a"

.PHONY: statusgo-shared-library statusgo-shared-library-tkl statusgo-shared-library-build
# Reuse matching native and backend artifacts. Preserve the normal SDS
# prerequisite, including support for supplied prebuilt SDS inputs.
statusgo-shared-library-tkl: statusgo-shared-library

statusgo-shared-library: TKL_LIBSDS = $(firstword $(wildcard $(LIBSDS) $(NIM_SDS_LIB_DIR)/libsds.a))
statusgo-shared-library: $(if $(filter true,$(NIM_SDS_BUILD_FROM_SOURCE)),$(LIBSDS)) $(LIBLOGOSDELIVERY)
	@test -n "$(TKL_LIBSDS)" || { echo "libsds not found in $(NIM_SDS_LIB_DIR); run 'make build-libsds' first" >&2; exit 1; }
	$(GOBIN_SHARED_LIB_CFLAGS) TKL_HIDE_EXPORTS=1 TKL_NATIVE_ARCHIVES='$(LIBLOGOSDELIVERY)' \
		CGO_CFLAGS='$(CGO_CFLAGS)' CGO_LDFLAGS='$(CGO_LDFLAGS) -Wl,-rpath,$(NIM_SDS_LIB_DIR)' \
		bash scripts/tkl_env.sh bash scripts/tkl_backend.sh build/bin/libstatus.$(GOBIN_SHARED_LIB_EXT) \
		$(MAKE) statusgo-shared-library-build \
		BUILD_TAGS='$(BUILD_TAGS)' \
		NIM_SDS_LIB_DIR='$(NIM_SDS_LIB_DIR)' NIM_SDS_INC_DIR='$(NIM_SDS_INC_DIR)' \
		LIBSDS='$(TKL_LIBSDS)'
	bash scripts/check_tkl_exports.sh build/bin/libstatus.$(GOBIN_SHARED_LIB_EXT)

.PHONY: test-tkl-backend
test-libtkl: test-tkl-backend
test-tkl-backend:
	python3 scripts/test_tkl_backend.py

statusgo-shared-library-build: generate
statusgo-shared-library-build: statusgo-c-bindings $(LIBSDS) $(LIBLOGOSDELIVERY) ##@cross-compile Build status-go as shared library for current platform
	@echo "Building shared library..."
	@echo "Tags: $(BUILD_TAGS)"
	CGO_LDFLAGS='$(CGO_LDFLAGS)' CGO_CFLAGS='$(CGO_CFLAGS)' \
 	go build \
		-tags '$(BUILD_TAGS)' \
		$(BUILD_FLAGS) \
		-buildmode=c-shared \
		-o build/bin/libstatus.$(GOBIN_SHARED_LIB_EXT)$(if $(filter Linux,$(detected_OS)),.0) \
		./build/bin/statusgo-lib
ifeq ($(detected_OS),Linux)
	# Build the versioned file directly, including when the public symlink exists.
	# Go replaces the final extension with .h; retain the public header name.
	mv build/bin/libstatus.$(GOBIN_SHARED_LIB_EXT).h build/bin/libstatus.h
	ln -sfn libstatus.$(GOBIN_SHARED_LIB_EXT).0 build/bin/libstatus.$(GOBIN_SHARED_LIB_EXT)
endif
	@echo "Shared library built:"
	@ls -la build/bin/libstatus.*

statusgo-android-library: NIM_DELIVERY_LIB_DIR = $(dir $(NIM_DELIVERY_ANDROID))
statusgo-android-library: NIM_DELIVERY_SYSTEM_LIBS = -lc++_static -lc++abi -llog -lm
statusgo-android-library: generate statusgo-c-bindings build-libsds-android build-liblogosdelivery-android ##@cross-compile Build status-go as Android mobile library
	@echo "Building Android mobile library..."
	$(ANDROID_BUILD_FLAGS) CGO_LDFLAGS="$(CGO_LDFLAGS)" CGO_CFLAGS="$(CGO_CFLAGS)" \
	$(ANDROID_TOKEN_ENV) go build -buildmode=c-shared -tags '$(MOBILE_BUILD_TAGS)' \
		-ldflags="-s -w -buildid= -checklinkname=0 -X github.com/status-im/status-go/vendor/github.com/ethereum/go-ethereum/metrics.EnabledStr=true" \
		-o "build/bin/libstatus.so" ./build/bin/statusgo-lib
	@echo "Android library built"
	@file build/bin/libstatus.so
	TKL_TARGET_OS=android NM="$(ANDROID_NDK_ROOT)/toolchains/llvm/prebuilt/$(HOST_OS)-x86_64/bin/llvm-nm" \
		bash scripts/check_tkl_exports.sh build/bin/libstatus.so

statusgo-ios-library: NIM_DELIVERY_LIB_DIR = $(dir $(NIM_DELIVERY_IOS))
statusgo-ios-library: NIM_DELIVERY_SYSTEM_LIBS = -lc++ -framework Security
statusgo-ios-library: generate statusgo-c-bindings build-libsds-ios build-liblogosdelivery-ios ##@cross-compile Build status-go as iOS mobile library
	@echo "Building iOS mobile library..."
	DEVELOPER_DIR="/Applications/Xcode.app/Contents/Developer" \
	CC="$$(xcrun --sdk $(IPHONE_SDK) --find clang)" \
	$(IOS_BUILD_FLAGS) CGO_LDFLAGS="$(CGO_LDFLAGS)" CGO_CFLAGS="$(CGO_CFLAGS)" \
	$(IOS_TOKEN_ENV) $(IOS_TOKEN_ARCHIVE) go build -buildmode=c-archive -tags '$(MOBILE_BUILD_TAGS)' \
		-ldflags="-checklinkname=0 -X github.com/status-im/status-go/vendor/github.com/ethereum/go-ethereum/metrics.EnabledStr=true" \
		-o "build/bin/libstatus.a" ./build/bin/statusgo-lib
	@echo "iOS library built"
	@file build/bin/libstatus.a

docker-image: SHELL := /bin/sh
docker-image: BUILD_TARGET ?= cmd
docker-image: ##@docker Build docker image (use DOCKER_IMAGE_NAME to set the image name)
	@echo "Building docker image..."
	docker build . \
		--build-arg 'build_tags=$(BUILD_TAGS)' \
		--build-arg 'build_flags=$(BUILD_FLAGS)' \
		--build-arg 'build_target=$(BUILD_TARGET)' \
		--label 'commit=$(GIT_COMMIT)' \
		--label 'author=$(GIT_AUTHOR)' \
		-t $(DOCKER_IMAGE_NAME):$(DOCKER_IMAGE_CUSTOM_TAG) \
		-t $(DOCKER_IMAGE_NAME):latest

clean-docker-images: SHELL := /bin/sh
clean-docker-images:
	docker rmi -f $$(docker image ls --filter="reference=$(DOCKER_IMAGE_NAME)" --quiet)

setup: ##@setup Install all tools
setup: setup-dev

setup-dev: ##@setup Install all necessary tools for development
setup-dev:
	echo "Replaced by Nix shell. Use 'make shell' or just any target as-is."

clean-generated: CLEANUP_GENERATED_FILES?=true
clean-generated: CLEANUP_GENERATED_FILES_DRY_RUN?=false
clean-generated: ##@generate Remove orphaned generated files
	@if [ "$(CLEANUP_GENERATED_FILES)" = "true" ]; then \
		./scripts/cleanup_generated_files.sh; \
	else \
	  	echo "Skipping cleanup of generated files"; \
	fi

generate: PACKAGES ?= $$(go list -e ./... | grep -v "/contracts/")
generate: GO_GENERATE_CMD ?= go tool go-generate-fast
generate: export GO_GENERATE_FAST_DEBUG ?= false
generate: export GO_GENERATE_FAST_RECACHE ?= false
generate: clean-generated
generate: ##@ Run generate for all given packages using go-generate-fast, fallback to `go generate` (e.g. for docker)
	@env -u CGO_CFLAGS -u CGO_LDFLAGS GOROOT=$$(go env GOROOT) $(GO_HOST_ENV) $(GO_GENERATE_CMD) $(PACKAGES)
	@env -u CGO_CFLAGS -u CGO_LDFLAGS $(GO_HOST_ENV) go generate -tags "use_logos_storage $(BUILD_TAGS)" ./pkg/services/logosstorage

generate-contracts:
	go generate ./contracts

download-tokens:
	echo "Downloading token lists..."; \
	GOROOT=$$(go env GOROOT) GOWORK=off go run -mod=mod ./pkg/services/wallet/token/local-token-lists/default-lists/downloader/main.go && \
	echo "token list downloaded successfully"

analyze-token-stores:
	$(TOKEN_ENV) go run -mod=mod ./pkg/services/wallet/token/local-token-lists/analyzer/main.go

prepare-release: clean-release
	mkdir -p $(RELEASE_DIR)
	zip -r $(RELEASE_DIR)/status-go-desktop.zip . -x *.git*
	${MAKE} clean

clean-release:
	rm -rf $(RELEASE_DIR)

docker-test: ##@tests Run tests in a docker container with golang.
	docker run --privileged --rm -it -v "$(PWD):$(DOCKER_TEST_WORKDIR)" -w "$(DOCKER_TEST_WORKDIR)" $(DOCKER_TEST_IMAGE) go test ${ARGS}

test: test-unit ##@tests Run basic, short tests during development

test-unit-prep: $(LOGOS_STORAGE_BUILD_DEPS) $(LIBSDS) $(LIBLOGOSDELIVERY)
test-unit-prep: generate
test-unit-prep: export BUILD_TAGS ?=
test-unit-prep: export UNIT_TEST_DRY_RUN ?= false
test-unit-prep: export UNIT_TEST_COUNT ?= 1
test-unit-prep: export UNIT_TEST_FAILFAST ?= true
test-unit-prep: export UNIT_TEST_USE_DEVELOPMENT_LOGGER ?= true

test-unit: test-unit-prep ##@tests Run unit and integration tests
test-unit-prepared: ##@tests Run the same tests on a tree that test-unit-prep already prepared
test-unit test-unit-prepared: export UNIT_TEST_RERUN_FAILS ?= true
test-unit test-unit-prepared: export UNIT_TEST_PACKAGES ?= $(call sh, go list -tags '$(BUILD_TAGS)' ./... | \
	grep -v /t/e2e | \
	grep -v /t/benchmarks | \
	grep -v /transactions/fake | \
	grep -v /test/unit-network)
test-unit test-unit-prepared:
	BUILD_TAGS='$(BUILD_TAGS)' LD_LIBRARY_PATH="$(RUNTIME_LIB_DIRS)" CGO_LDFLAGS="$(CGO_LDFLAGS)" CGO_CFLAGS="$(CGO_CFLAGS)" \
	$(TOKEN_ENV) ./scripts/run_unit_tests.sh

test-single: test-unit-prep
	LD_LIBRARY_PATH="$(RUNTIME_LIB_DIRS)" CGO_LDFLAGS="$(CGO_LDFLAGS)" CGO_CFLAGS="$(CGO_CFLAGS)" \
	$(TOKEN_ENV) go test -v -tags '$(strip $(BUILD_TAGS) test_fast_kdf)' $(PKG) -run '$(TEST)' $(if $(TESTIFY_M),-testify.m '$(TESTIFY_M)')

test-unit-network: test-unit-prep
test-unit-network: export UNIT_TEST_RERUN_FAILS ?= false
test-unit-network: export UNIT_TEST_PACKAGES ?= $(call sh, go list ./test/unit-network/...)
test-unit-network: ##@tests Run unit and integration tests with network access
	$(TOKEN_ENV) ./scripts/run_unit_tests.sh

test-unit-race: export GOTEST_EXTRAFLAGS=-race
test-unit-race: test-unit ##@tests Run unit and integration tests with -race flag

test-functional: generate
test-functional: export FUNCTIONAL_TESTS_DOCKER_UID ?= $(call sh, id -u)
test-functional: export USE_LOGOS_STORAGE := $(USE_LOGOS_STORAGE)
test-functional: export USE_TORRENT := $(USE_TORRENT)
test-functional:
	@./scripts/run_functional_tests.sh

test-functional-compatibility: generate
test-functional-compatibility: export FUNCTIONAL_TESTS_DOCKER_UID ?= $(call sh, id -u)
test-functional-compatibility: export USE_LOGOS_STORAGE := $(USE_LOGOS_STORAGE)
test-functional-compatibility: export FUNCTIONAL_TESTS_MARKER := compatibility
test-functional-compatibility: export FUNCTIONAL_TESTS_RERUNS := 6
test-functional-compatibility: ##@tests Cross-version chat compatibility smoke tests (set PEER_IMAGES or PEER_REFS)
	@./scripts/run_functional_tests.sh

benchmark: export FUNCTIONAL_TESTS_DOCKER_UID ?= $(call sh, id -u)
benchmark:
	@./scripts/run_benchmark.sh

empty :=
space := $(empty) $(empty)
comma := ,

lint-argon2-fork: ##@lint Check internal/crypto/argon2 is upstream x/crypto (go.mod version) + argon2.patch
	./scripts/check_argon2_fork.sh

lint-panics: generate
	GOFLAGS=-tags='$(subst $(space),$(comma),$(strip $(BUILD_TAGS) lint))' \
	$(TOKEN_ENV) go tool goroutine-defer-guard -test=false -target github.com/status-im/status-go/internal/panics.LogOnPanic ./...

lint-nim-pins: ##@lint Check that every copy of the Nim pins matches status_go.nimble
	bash scripts/check_nim_pins.sh

lint: generate lint-panics lint-argon2-fork lint-nim-pins
lint:
	$(TOKEN_ENV) golangci-lint --build-tags '$(BUILD_TAGS) lint' run ./...

lint-fix: generate
	$(TOKEN_ENV) golangci-lint --build-tags '$(BUILD_TAGS) lint' run --fix ./...

clean: clean-storage clean-libtkl ##@other Cleanup
	rm -fr build/bin/*

.PHONY: build-libtkl nim-libtkl clean-libtkl test-libtkl test-libtkl-coexistence
build-libtkl: ##@build Prepare the pinned native token library
	bash scripts/tkl_native.sh

# scripts/tkl_native.sh passes the output directory and the target: a mobile
# platform (TKL_PLATFORM, spelled by this file as for libsds), or the desktop
# flags of Go's compiler (TKL_NIM_FLAGS) with, for a cross build, the target's
# NIM_SEAL_* tools. libtkl is linked next to libsds, so it is sealed.
NIM_TKL_ABI = $(call NIM_PKG_DIR,tokenlists)/abi
nim-libtkl: NIM_FLAGS = $(if $(filter ANDROID,$(TKL_PLATFORM)),$(NIM_FLAGS_ANDROID) --passC:-fPIC,$(if $(filter IOS,$(TKL_PLATFORM)),$(NIM_FLAGS_IOS),$(TKL_NIM_FLAGS)))
nim-libtkl: NIM_SEAL_TOOLS = $(if $(filter ANDROID,$(TKL_PLATFORM)),$(NIM_SEAL_TOOLS_ANDROID))
nim-libtkl: NIM_PARAMS ?= $(NIM_POLICY_TKL)
nim-libtkl: | nimble.paths
	@test -n "$(NIM_LIB_DIR)" || { echo "Error: nim-libtkl needs NIM_LIB_DIR; run make build-libtkl" >&2; exit 1; }
	rm -rf "$(NIM_LIB_DIR)/nimcache"
	$(call NIM_COMPILE,$(NIM_TKL_ABI)/libtkl.nim,staticlib,libtkl.a,--noLinking)
	$(call NIM_SEAL,tkl_,$(NIM_LIB_DIR)/link/libtkl.a)
	cp "$(NIM_TKL_ABI)/tkl.h" "$(NIM_LIB_DIR)/link/"

.PHONY: build-liblogosdelivery build-liblogosdelivery-android build-liblogosdelivery-ios
# liblogosdelivery, linked into every Go build: on the app's policy, without
# RLN, and sealed like libtkl, with Leopard-RS's archive from the nimcache, for
# an image it will share with the other Nim runtimes. Its C API and the kernel
# API (waku_*), which the Go bindings call too, stay global. Leopard-RS is built
# by CMake during the compile: portable, position-independent and, for a cross
# build, with the target's tools. The sealed archive needs the C++ runtime.
NIM_DELIVERY_LIBRARY = $(call NIM_PKG_DIR,logos_delivery)/library
# Its version as logos-delivery's own flake sets it: v<version>-g<revision>.
NIM_DELIVERY_VERSION = v$$(sed -n -E 's/^version *= *"([^"]+)".*/\1/p' "$(call NIM_PKG_DIR,logos_delivery)/logos_delivery.nimble")-g$$(sed -n -E 's/.*"vcsRevision": *"([0-9a-f]{6}).*/\1/p' "$(call NIM_PKG_DIR,logos_delivery)/nimblemeta.json" | head -n 1)
# MSYS2's cmake needs the generator nim-leopard's own Windows flags name.
NIM_DELIVERY_LEOPARD_Windows = -G\\\"MSYS Makefiles\\\"
NIM_DELIVERY_LEOPARD = $(NIM_DELIVERY_LEOPARD_$(detected_OS)) -DCMAKE_BUILD_TYPE=Release -DENABLE_OPENMP=off -DCOMPILER_SUPPORTS_MARCH_NATIVE=FALSE -DCMAKE_POSITION_INDEPENDENT_CODE=ON
# On x86 Leopard-RS includes <tmmintrin.h>, whose SSSE3 intrinsics compile only
# with the flag; it checks the CPU before it uses them. As delivery's config.nims.
# $(call NIM_DELIVERY_LEOPARD_X86,<target architecture>)
NIM_DELIVERY_LEOPARD_X86 = $(if $(filter x86_64 amd64,$(1)),-DCMAKE_CXX_FLAGS=-mssse3)
# $(call NIM_DELIVERY_BUILD,<extra Leopard-RS CMake flags>,<extra flags>)
NIM_DELIVERY_BUILD = rm -rf "$(NIM_LIB_DIR)/nimcache" && \
	$(call NIM_COMPILE,$(NIM_DELIVERY_LIBRARY)/liblogosdelivery.nim,staticlib,liblogosdelivery.a,--noLinking --noMain -d:disable_rln \
	-d:ffiOutputDir=\"$(NIM_LIB_DIR)/link/generated\" -d:git_version=\"$(NIM_DELIVERY_VERSION)\" --passC:-fvisibility=hidden --passC:-fno-common \
	-d:LeopardCmakeFlags=\"$(NIM_DELIVERY_LEOPARD) $(1)\" $(2)) && \
	$(call NIM_SEAL,logosdelivery_ waku_,$(NIM_LIB_DIR)/link/liblogosdelivery.a) && \
	cp "$(NIM_DELIVERY_LIBRARY)/liblogosdelivery.h" "$(NIM_LIB_DIR)/link/"

NIM_DELIVERY_DESKTOP = $(NIM_DELIVERY_DIR)/desktop/link/liblogosdelivery.a
NIM_DELIVERY_ANDROID = $(NIM_DELIVERY_DIR)/android-$(or $(ARCH),unset)/link/liblogosdelivery.a
NIM_DELIVERY_IOS = $(NIM_DELIVERY_DIR)/$(NIM_IOS_SDK)-$(NIM_IOS_ARCH)/link/liblogosdelivery.a
NIM_DELIVERY_TARGETS = $(NIM_DELIVERY_DESKTOP) $(NIM_DELIVERY_ANDROID) $(NIM_DELIVERY_IOS)
$(NIM_DELIVERY_TARGETS): NIM_PARAMS ?= $(NIM_POLICY_TKL) -d:useMalloc
$(NIM_DELIVERY_TARGETS): NIM_LIB_DIR = $(patsubst %/link/,%,$(dir $@))
$(NIM_DELIVERY_ANDROID): NIM_FLAGS = $(NIM_FLAGS_ANDROID) --passC:-fPIC
$(NIM_DELIVERY_ANDROID): NIM_SEAL_TOOLS = $(NIM_SEAL_TOOLS_ANDROID)
$(NIM_DELIVERY_IOS): NIM_FLAGS = $(NIM_FLAGS_IOS)

# g++ on Linux gives C++ inline variables (BoringSSL's, libstdc++'s) the
# unique binding, which GNU objcopy cannot make local: weak symbols instead.
$(NIM_DELIVERY_DESKTOP): NIM_DELIVERY_GCC = $(if $(filter Linux,$(detected_OS)),$(if $(findstring --cc:clang,$(NIM_PARAMS)),,--passC:-fno-gnu-unique))
$(NIM_DELIVERY_DESKTOP): nimble.paths FORCE
	@$(call NIM_BUILD_IF_CHANGED,$@,echo "Building liblogosdelivery: $@" && \
		$(call NIM_DELIVERY_BUILD,$(call NIM_DELIVERY_LEOPARD_X86,$(or $(ARCH),$(shell uname -m))),$(if $(filter Windows,$(detected_OS)),,--passC:-fPIC) $(NIM_DELIVERY_GCC)))

ifeq ($(NIM_DELIVERY_BUILD_FROM_SOURCE),false)
$(LIBLOGOSDELIVERY):
	@test -f $(LIBLOGOSDELIVERY) || (echo "Error: liblogosdelivery not found at $(LIBLOGOSDELIVERY)" && exit 1)
endif

build-liblogosdelivery: $(LIBLOGOSDELIVERY) ##@build Build the sealed liblogosdelivery

$(NIM_DELIVERY_ANDROID): nimble.paths FORCE
	@$(call NIM_BUILD_IF_CHANGED,$@,echo "Building liblogosdelivery: $@" && \
		$(call NIM_DELIVERY_BUILD,-DCMAKE_SYSTEM_NAME=Linux -DCMAKE_C_COMPILER=$(NIM_ANDROID_CC) \
		-DCMAKE_CXX_COMPILER=$(NIM_ANDROID_CC)++ -DCMAKE_CXX_FLAGS=-DANDROID \
		-DCMAKE_AR=$(NIM_ANDROID_BIN)/llvm-ar -DCMAKE_RANLIB=$(NIM_ANDROID_BIN)/llvm-ranlib,\
		-d:LeopardExtraCompilerFlags=-fno-openmp -d:LeopardExtraLinkerFlags=-fno-openmp))

$(NIM_DELIVERY_IOS): nimble.paths FORCE
	@$(call NIM_BUILD_IF_CHANGED,$@,echo "Building liblogosdelivery: $@" && \
		$(call NIM_DELIVERY_BUILD,-DCMAKE_SYSTEM_NAME=iOS -DCMAKE_OSX_SYSROOT=$$(xcrun --sdk $(NIM_IOS_SDK) --show-sdk-path) \
		-DCMAKE_OSX_ARCHITECTURES=$(NIM_IOS_ARCH) -DCMAKE_OSX_DEPLOYMENT_TARGET=$(or $(IOS_TARGET),13.0) \
		$(call NIM_DELIVERY_LEOPARD_X86,$(NIM_IOS_ARCH))))

build-liblogosdelivery-android: $(NIM_DELIVERY_ANDROID)
build-liblogosdelivery-ios: $(NIM_DELIVERY_IOS)

clean-libtkl: ##@other Remove the token-library build
	bash scripts/tkl_native.sh clean

test-libtkl: ##@test Check native dependency reuse and public ABI
	python3 scripts/test_tkl_native.py
	python3 scripts/test_tkl_mobile_make.py
	bash scripts/tkl_env.sh go test -tags tkl ./internal/tklbuild

test-libtkl-coexistence: $(LIBSDS) ##@test Check token-library and SDS runtimes in one process
	LD_LIBRARY_PATH="$(NIM_SDS_LIB_DIR)" CGO_CFLAGS='$(CGO_CFLAGS)' CGO_LDFLAGS='$(CGO_LDFLAGS)' \
		bash scripts/tkl_env.sh go test -v -count=1 -tags tkl_coexistence ./internal/tklbuild

git-clean:
	git clean -xf

deep-clean: clean git-clean
	rm -Rdf .ethereumtest/StatusChain

tidy:
	go mod tidy

# Temporarily redirect the well-known `vendor` target to `vendor-hash`.
# This target will be removed in the future.
vendor: vendor-hash

# https://gitlab.com/peerdb/peerdb/-/blob/d1dbd0c6533dca16bf57322b57cc8fb6ab897a66/nix-update.sh
# After stopping vendoring https://github.com/status-im/status-go/pull/6951,
# we have to manually update `vendorHash` in the nix derivation.
# This target runs the nix build, extracts the expected vendorHash and updates with it the nix derivation.
vendor-hash:
	@echo "$(GREEN)Running nix build...$(RESET)"; \
	NIX_OUTPUT="$$(nix build --extra-experimental-features 'nix-command flakes' '.?submodules=1#status-go-library' 2>&1)"; \
	CURRENT_VENDOR_HASH="$$(echo $${NIX_OUTPUT} | sed -n 's/.*specified:[[:space:]]*\(sha256-[A-Za-z0-9+/=]*\).*/\1/p' | head -1)"; \
	NEW_VENDOR_HASH="$$(echo $${NIX_OUTPUT} | sed -n 's/.*got:[[:space:]]*\(sha256-[A-Za-z0-9+/=]*\).*/\1/p' | head -1)"; \
	sed -i '' "s|vendorHash = \"$${CURRENT_VENDOR_HASH}\";|vendorHash = \"$${NEW_VENDOR_HASH}\";|g" ./nix/pkgs/status-go/library/default.nix; \
	echo "Replaced vendorHash $${CURRENT_VENDOR_HASH} with $${NEW_VENDOR_HASH}"


migration: DEFAULT_MIGRATION_PATH := internal/db/appdatabase/migrations/sql
migration:
	touch $(DEFAULT_MIGRATION_PATH)/$$(date '+%s')_$(D).up.sql

migration-check:
	bash scripts/migration_check.sh

commit-check: SHELL := /bin/sh
commit-check:
	@bash scripts/commit_check.sh

version: SHELL := /bin/sh
version:
	@./scripts/version.sh

tag-version:
	bash scripts/tag_version.sh $(TARGET_COMMIT)

migration-wallet: DEFAULT_WALLET_MIGRATION_PATH := internal/db/walletdb/migrations/sql
migration-wallet:
	touch $(DEFAULT_WALLET_MIGRATION_PATH)/$$(date +%s)_$(D).up.sql

install-git-hooks: SHELL := /bin/sh
install-git-hooks:
	@ln -sf $(if $(filter $(detected_OS), Linux),-r,) \
		$(GIT_ROOT)/githooks/* $(GIT_HOOKS_DIR)

# Do not install repository hooks when Make is run from a submodule or worktree:
# its .git file points at the host repository's Git metadata.
ifneq ($(wildcard $(GIT_ROOT)/.git/config),)
-include install-git-hooks
endif
.PHONY: install-git-hooks

migration-protocol: DEFAULT_PROTOCOL_PATH := internal/protocol/migrations/sqlite
migration-protocol:
	touch $(DEFAULT_PROTOCOL_PATH)/$$(date +%s)_$(D).up.sql

.PHONY: pytest-lint
pytest-lint:
	$(MAKE) -C test/functional lint

generate-db: ##@build Generate fake sqlite DBs in ./build directory for IDE SQL inspections
	LD_LIBRARY_PATH="$(RUNTIME_LIB_DIRS)" CGO_LDFLAGS="$(CGO_LDFLAGS)" CGO_CFLAGS="$(CGO_CFLAGS)" \
	go run tools/generate-db/main.go -out-dir build/db
