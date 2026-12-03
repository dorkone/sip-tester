# SIP Tester build
#
#   make                 native binary into dist/
#   make windows         cross-compile dist/SIPTester-windows-amd64.exe (needs mingw-w64)
#   make macos-app       on a Mac: dist/SIP Tester.app   (GOARCH=amd64|arm64 to choose)
#   make test            run the test suite            (TESTFLAGS=-short skips the internet test)
#   make lint            formatting, unhandled errors, deprecated APIs
#   make vuln            known vulnerabilities in dependencies
#   make run             build and start the app
#   make clean
#
#   make setup-noroot           Linux without sudo: unpack the GUI dev headers privately
#   make setup-noroot-windows   ...and the Windows cross-compiler too (~400 MB)
#
# VERSION=v1.2.3 stamps the build (shown in the window title); by default the
# current git tag or commit is used.

SHELL       := /bin/sh
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS     := -s -w -X main.version=$(VERSION)
GOOS        := $(shell go env GOOS)
HOSTARCH    := $(shell go env GOARCH)
DIST        := dist
TESTFLAGS   ?=

# ---------------------------------------------------------------------------
# No-root fallback (Linux only).
#
# The GUI needs the development files of OpenGL, X11, Wayland and xkbcommon.
# Normally:  sudo apt install pkg-config libgl1-mesa-dev xorg-dev \
#                              libwayland-dev libxkbcommon-dev
# Without sudo, "make setup-noroot" downloads the same packages (no
# privileges needed) and unpacks them under $(SIPDEV). When the system
# packages are missing and that folder exists, the build uses it
# automatically. SIPDEV_FORCE=1 uses it even if the system packages exist.
# ---------------------------------------------------------------------------
SIPDEV      ?= $(HOME)/.local/sipdev
MULTIARCH   := $(shell gcc -print-multiarch 2>/dev/null || echo x86_64-linux-gnu)
HAVE_SYSDEV := $(shell pkg-config --exists gl x11 wayland-client xkbcommon 2>/dev/null && echo yes)

USE_PRIVATE :=
ifeq ($(GOOS),linux)
ifneq ($(wildcard $(SIPDEV)/sysroot),)
ifeq ($(HAVE_SYSDEV),)
USE_PRIVATE := 1
endif
ifdef SIPDEV_FORCE
USE_PRIVATE := 1
endif
endif
endif

ifdef USE_PRIVATE
export SIPDEV
export PATH        := $(SIPDEV)/bin:$(PATH)
export CGO_CFLAGS  := -I$(SIPDEV)/sysroot/usr/include
export CGO_LDFLAGS := -L$(SIPDEV)/lib
endif

# Windows cross-compiler: the system one, else the privately unpacked copy.
MINGW_BIN :=
MINGW_CC  := x86_64-w64-mingw32-gcc
ifeq ($(shell command -v x86_64-w64-mingw32-gcc 2>/dev/null),)
MINGW_BIN := $(SIPDEV)/mingw/usr/bin
endif
ifdef SIPDEV_FORCE
MINGW_BIN := $(SIPDEV)/mingw/usr/bin
endif
ifneq ($(MINGW_BIN),)
MINGW_CC  := $(MINGW_BIN)/x86_64-w64-mingw32-gcc-posix
endif
WINDRES   := $(if $(MINGW_BIN),$(MINGW_BIN)/,)x86_64-w64-mingw32-windres

NATIVE    := $(DIST)/siptester-$(GOOS)-$(HOSTARCH)
WINEXE    := $(DIST)/SIPTester-windows-amd64.exe
# Compiled Windows resources (the .exe icon). The Go linker picks up any
# *_windows_amd64.syso in the main package automatically.
WINRES    := rsrc_windows_amd64.syso
MACAPP    := $(DIST)/SIP Tester.app
MACARCH   := $(if $(GOARCH),$(GOARCH),$(HOSTARCH))

.PHONY: all build windows macos-app test lint vuln run clean info setup-noroot setup-noroot-windows

all: build

build:
	@mkdir -p $(DIST)
	go build -ldflags "$(LDFLAGS)" -o $(NATIVE) .
	@echo "built $(NATIVE)"

run: build
	./$(NATIVE)

test:
	go vet ./...
	go test $(TESTFLAGS) ./...

# Static checks: formatting, unhandled errors, deprecated APIs, common bugs.
# errcheck runs without its usual exemptions (writes to in-memory buffers
# and the like), which is how strictly GoLand's inspection reports them.
# The tools are run at pinned versions and need no installation.
ERRCHECK    := github.com/kisielk/errcheck@v1.30.0
STATICCHECK := honnef.co/go/tools/cmd/staticcheck@v0.8.2
lint:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "run gofmt on the files above"; exit 1; }
	go vet ./...
	go run $(ERRCHECK) -excludeonly -exclude /dev/null ./...
	go run $(STATICCHECK) -checks "all,-ST1000,-ST1003,-ST1020,-ST1021,-ST1022" ./...

# Known vulnerabilities in the dependencies that this code actually reaches.
vuln:
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

$(WINRES): assets/icon/app.rc assets/icon/sip-trace-charcoal.ico
	@if command -v "$(WINDRES)" >/dev/null 2>&1; then \
		cd assets/icon && "$(WINDRES)" -O coff -o ../../$(WINRES) app.rc; \
	else \
		echo "warning: $(WINDRES) not found; the .exe will have no icon"; \
	fi

windows: $(WINRES)
	@mkdir -p $(DIST)
	@command -v "$(MINGW_CC)" >/dev/null 2>&1 || { \
		echo "No Windows cross-compiler. Install it:  sudo apt install gcc-mingw-w64-x86-64"; \
		echo "or without sudo:                       make setup-noroot-windows"; exit 1; }
	env -u CGO_CFLAGS -u CGO_LDFLAGS PATH="$(if $(MINGW_BIN),$(MINGW_BIN):,)$$PATH" \
		CGO_ENABLED=1 GOOS=windows GOARCH=amd64 CC="$(MINGW_CC)" \
		go build -ldflags "-H windowsgui $(LDFLAGS) -extldflags=-static" -o $(WINEXE) .
	@echo "built $(WINEXE)"

macos-app:
	@rm -rf "$(MACAPP)"
	@mkdir -p "$(MACAPP)/Contents/MacOS" "$(MACAPP)/Contents/Resources"
	CGO_ENABLED=1 GOOS=darwin GOARCH=$(MACARCH) go build -ldflags "$(LDFLAGS)" -o "$(MACAPP)/Contents/MacOS/siptester" .
	cp assets/icon/sip-trace-charcoal.icns "$(MACAPP)/Contents/Resources/icon.icns"
	sed 's/@VERSION@/$(patsubst v%,%,$(VERSION))/g' assets/macos/Info.plist > "$(MACAPP)/Contents/Info.plist"
	@echo "built $(MACAPP) ($(MACARCH))"

clean:
	rm -rf $(DIST) $(WINRES)

# Shows which toolchain a build would use.
info:
	@echo "version:            $(VERSION)"
	@echo "system GUI headers: $(if $(HAVE_SYSDEV),yes,no)"
	@echo "private copy:       $(if $(USE_PRIVATE),in use ($(SIPDEV)),not used)"
	@echo "windows compiler:   $(MINGW_CC)"

# ---------------------------------------------------------------------------
# No-root setup. Layout created under $(SIPDEV):
#   debs/        downloaded .deb files (may be deleted afterwards)
#   sysroot/     the -dev packages, unpacked: headers and "libX.so" links
#   lib/         "libX.so" links re-pointed at the runtime libraries the
#                system already has (the ones inside sysroot/ dangle)
#   bin/pkg-config   stand-in that answers with the two paths above
#   mingw/       the Windows cross-compiler, unpacked (setup-noroot-windows)
# ---------------------------------------------------------------------------
NOROOT_DEBS := libgl-dev libglx-dev libegl-dev libgles-dev libglvnd-dev \
	libx11-dev libxrandr-dev libxcursor-dev libxinerama-dev libxi-dev \
	libxxf86vm-dev libxrender-dev libxfixes-dev libxext-dev x11proto-dev \
	libxkbcommon-dev libwayland-dev
MINGW_DEBS := gcc-mingw-w64-x86-64-posix gcc-mingw-w64-x86-64-posix-runtime \
	gcc-mingw-w64-base binutils-mingw-w64-x86-64 mingw-w64-x86-64-dev mingw-w64-common

setup-noroot:
	mkdir -p "$(SIPDEV)/debs" "$(SIPDEV)/sysroot" "$(SIPDEV)/lib" "$(SIPDEV)/bin"
	cd "$(SIPDEV)/debs" && apt download $(NOROOT_DEBS)
	for f in "$(SIPDEV)"/debs/*.deb; do dpkg -x "$$f" "$(SIPDEV)/sysroot"; done
	for l in "$(SIPDEV)/sysroot/usr/lib/$(MULTIARCH)"/*.so; do \
		b=$$(basename "$$l"); \
		t=$$(ls "/usr/lib/$(MULTIARCH)/$$b".* 2>/dev/null | head -1); \
		if [ -n "$$t" ]; then ln -sf "$$t" "$(SIPDEV)/lib/$$b"; fi; \
	done
	for need in libGL.so libX11.so libXrandr.so libXcursor.so libXinerama.so libXi.so libXxf86vm.so libxkbcommon.so libwayland-client.so; do \
		[ -e "$(SIPDEV)/lib/$$need" ] || echo "WARNING: no runtime library for $$need on this system; linking will fail"; \
	done
	install -m 755 tools/pkg-config-standin "$(SIPDEV)/bin/pkg-config"
	@echo "Private build files are in $(SIPDEV). Now run: make"

setup-noroot-windows: setup-noroot
	mkdir -p "$(SIPDEV)/mingw-debs" "$(SIPDEV)/mingw"
	cd "$(SIPDEV)/mingw-debs" && apt download $(MINGW_DEBS)
	for f in "$(SIPDEV)"/mingw-debs/*.deb; do dpkg -x "$$f" "$(SIPDEV)/mingw"; done
	@echo "Windows cross-compiler is in $(SIPDEV)/mingw. Now run: make windows"
